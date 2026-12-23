package priceoracle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/0xPolygon/polygon-edge/chain"
	"github.com/0xPolygon/polygon-edge/helper/common"
	"github.com/0xPolygon/polygon-edge/secrets"
	"github.com/0xPolygon/polygon-edge/types"
)

type PriceFeed interface {
	// GetPrice returns the USD price per 1 HYDRA with 8 decimals precision
	GetPrice(header *types.Header) (*big.Int, error)
}

type dummyPriceFeed struct{}

func NewDummyPriceFeed() (PriceFeed, error) {
	return &dummyPriceFeed{}, nil
}

func (d *dummyPriceFeed) GetPrice(header *types.Header) (*big.Int, error) {
	return nil, nil
}

const (
	coinGeckoTimeout = 20 * time.Second

	// The pool is used only after CoinGecko had time to publish the price of the day, because
	// votes from different sources may not match. The delays count from the start of the voting.
	noPriceFallbackDelay = uint64(30 * 60) // CoinGecko answers, but has no price for the day
	errorFallbackDelay   = uint64(90 * 60) // CoinGecko does not answer

	// Allowed distance of the pool price from the last accepted price, in basis points
	baseDeviationBps   = uint64(1500)
	dailyDeviationBps  = uint64(200)
	maxDeviationBps    = uint64(5000)
	baseRPCURLsDisable = "off"
)

var (
	coinGeckoURL = "https://api.coingecko.com"

	// errNoPrice means that CoinGecko has no price for the requested day
	errNoPrice = errors.New("CoinGecko has no price for the day")
)

// lastPriceFn returns the last price accepted by the chain and its age in days
type lastPriceFn func(header *types.Header) (price *big.Int, ageDays uint64, err error)

// fallbackPriceFeed returns the USD price (8 decimals) for the UTC day starting at dayStart
type fallbackPriceFeed interface {
	price(dayStart uint64) (*big.Int, error)
}

type priceFeed struct {
	coinGeckoAPIKey string
	forks           *chain.Forks
	fallback        fallbackPriceFeed
	lastPrice       lastPriceFn
}

func NewPriceFeed(
	secretsManagerConfig *secrets.SecretsManagerConfig,
	forks *chain.Forks,
	lastPrice lastPriceFn,
) (PriceFeed, error) {
	apiKey, ok := secretsManagerConfig.Extra[secrets.CoinGeckoAPIKey].(string)
	if !ok {
		return nil, fmt.Errorf(secrets.CoinGeckoAPIKey + " is not a string")
	}

	feed := &priceFeed{coinGeckoAPIKey: apiKey, forks: forks, lastPrice: lastPrice}

	endpoints := defaultBaseRPCs

	if raw, exists := secretsManagerConfig.Extra[secrets.BaseRPCURLs]; exists {
		urls, ok := raw.(string)
		if !ok {
			return nil, errors.New(secrets.BaseRPCURLs + " is not a string")
		}

		endpoints = parseEndpoints(urls)
	}

	if len(endpoints) > 0 {
		if len(endpoints) < poolQuorum {
			return nil, fmt.Errorf("%s needs at least %d endpoints", secrets.BaseRPCURLs, poolQuorum)
		}

		feed.fallback = newPoolPriceFeed(endpoints)
	}

	return feed, nil
}

// parseEndpoints splits a comma separated list and drops duplicates, so one endpoint cannot confirm itself
func parseEndpoints(urls string) []string {
	var (
		endpoints []string
		seen      = make(map[string]bool)
	)

	if strings.TrimSpace(urls) == baseRPCURLsDisable {
		return nil
	}

	for _, url := range strings.Split(urls, ",") {
		url = strings.TrimSpace(url)
		if url != "" && !seen[url] {
			seen[url] = true

			endpoints = append(endpoints, url)
		}
	}

	return endpoints
}

func (p *priceFeed) GetPrice(header *types.Header) (*big.Int, error) {
	isPriceOracleFixed := p.forks.At(header.Number).PriceOracleFix

	price, err := p.coinGeckoPrice(isPriceOracleFixed)
	if err == nil {
		return price, nil
	}

	// before the fork the votes are for the price of the previous day, which the fallback does not provide
	if p.fallback == nil || !isPriceOracleFixed || !fallbackAllowed(header.Timestamp, err) {
		return nil, err
	}

	price, fallbackErr := p.fallbackPrice(header)
	if fallbackErr != nil {
		return nil, fmt.Errorf("%w; fallback: %w", err, fallbackErr)
	}

	return price, nil
}

// fallbackAllowed checks if CoinGecko had enough time to provide a price
func fallbackAllowed(timestamp uint64, coinGeckoErr error) bool {
	delay := errorFallbackDelay
	if errors.Is(coinGeckoErr, errNoPrice) {
		delay = noPriceFallbackDelay
	}

	return timestamp%secondsInADay >= dailyVotingStartTime+delay
}

// fallbackPrice returns the pool price, if it is plausible compared to the last accepted price
func (p *priceFeed) fallbackPrice(header *types.Header) (*big.Int, error) {
	last, ageDays, err := p.lastPrice(header)
	if err != nil {
		return nil, fmt.Errorf("get last accepted price: %w", err)
	}

	if last == nil || last.Sign() <= 0 {
		return nil, errors.New("no accepted price to compare with")
	}

	price, err := p.fallback.price(header.Timestamp - header.Timestamp%secondsInADay)
	if err != nil {
		return nil, err
	}

	allowed := maxDeviationBps
	if ageDays < (maxDeviationBps-baseDeviationBps)/dailyDeviationBps {
		allowed = baseDeviationBps + ageDays*dailyDeviationBps
	}

	if price.Sign() <= 0 || !withinBps(price, last, allowed) {
		return nil, fmt.Errorf("pool price %s is too far from the last accepted price %s", price, last)
	}

	return price, nil
}

func (p *priceFeed) coinGeckoPrice(isPriceOracleFixed bool) (*big.Int, error) {
	req, err := p.buildCoingeckoReq(isPriceOracleFixed)
	if err != nil {
		return nil, fmt.Errorf("generating CoinGecko request failed: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), coinGeckoTimeout)
	defer cancel()

	body, err := common.FetchData(req.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("get price from CoinGecko failed: %w", err)
	}

	var priceData PriceDataCoinGecko

	err = json.Unmarshal(body, &priceData)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	if priceData.ID != "hydra" {
		return nil, errors.New("unexpected answer from CoinGecko")
	}

	price, err := common.ConvertFloatToBigInt(priceData.MarketData.CurrentPrice.USD, 8)
	if err != nil {
		return nil, fmt.Errorf("failed to convert price to big.Int: %w", err)
	}

	// days without trades have no market data; the contract rejects a zero price
	if price.Sign() <= 0 {
		return nil, errNoPrice
	}

	return price, nil
}

// buildCoingeckoReq creates an HTTP request using either today or yesterday’s date, depending on isPriceOracleFixed.
func (p *priceFeed) buildCoingeckoReq(isPriceOracleFixed bool) (*http.Request, error) {
	var date string
	if isPriceOracleFixed {
		date = getDateFormatted(timeNow().UTC())
	} else {
		date = getDateFormatted(timeNow().UTC().AddDate(0, 0, -1))
	}

	apiURL := fmt.Sprintf(`%s/api/v3/coins/hydra/history?date=%s`, coinGeckoURL, date)

	req, err := common.GenerateThirdPartyJSONRequest(apiURL)
	if err != nil {
		return nil, err
	}

	// Add the key in the header
	req.Header.Add("x-cg-demo-api-key", p.coinGeckoAPIKey)

	return req, nil
}

type PriceDataCoinGecko struct {
	ID         string `json:"id"`
	Symbol     string `json:"symbol"`
	Name       string `json:"name"`
	MarketData struct {
		CurrentPrice struct {
			USD float64 `json:"usd"`
		} `json:"current_price"`
	} `json:"market_data"`
}

// getDateFormatted returns the date in the format dd-mm-yyyy for a given time.
func getDateFormatted(time time.Time) string {
	return time.Format("02-01-2006")
}

var timeNow = func() time.Time {
	return time.Now().UTC()
}
