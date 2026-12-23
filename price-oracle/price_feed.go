package priceoracle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/0xPolygon/polygon-edge/chain"
	"github.com/0xPolygon/polygon-edge/helper/common"
	"github.com/0xPolygon/polygon-edge/secrets"
	"github.com/0xPolygon/polygon-edge/types"
	"github.com/hashicorp/go-hclog"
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
	fallbackDelay = uint64(90 * 60)

	// Allowed distance of the pool price from the last accepted price, in basis points
	baseDeviationBps  = uint64(1000)
	dailyDeviationBps = uint64(200)
	maxDeviationBps   = uint64(2500)

	// The contract groups votes that are within 1% of each other
	voteGroupBps = uint64(100)
	// Share of the total voting power that must have voted for another price to hold back a pool vote.
	// A smaller share is ignored, so that one small validator cannot stop the fallback for all.
	conflictPowerPercent = 10

	baseRPCURLsEnable  = "on"
	baseRPCURLsDisable = "off"
)

var (
	coinGeckoURL = "https://api.coingecko.com"

	// errNoPrice means that CoinGecko has no price for the requested day
	errNoPrice = errors.New("CoinGecko has no price for the day")
)

// stateFn returns the price oracle state at the current head
type stateFn func() (PriceOracleState, error)

// fallbackPriceFeed returns the USD price (8 decimals) for the UTC day starting at dayStart
type fallbackPriceFeed interface {
	price(dayStart uint64) (*big.Int, error)
}

type priceFeed struct {
	coinGeckoAPIKey string
	forks           *chain.Forks
	fallback        fallbackPriceFeed
	state           stateFn
}

func NewPriceFeed(
	logger hclog.Logger,
	secretsManagerConfig *secrets.SecretsManagerConfig,
	forks *chain.Forks,
	state stateFn,
) (PriceFeed, error) {
	apiKey, ok := secretsManagerConfig.Extra[secrets.CoinGeckoAPIKey].(string)
	if !ok {
		return nil, fmt.Errorf(secrets.CoinGeckoAPIKey + " is not a string")
	}

	feed := &priceFeed{coinGeckoAPIKey: apiKey, forks: forks, state: state}

	// the fallback is optional: a mistake in its configuration must not stop a validator
	endpoints, err := fallbackEndpoints(secretsManagerConfig.Extra[secrets.BaseRPCURLs])
	if err != nil {
		logger.Error("the price fallback is disabled, invalid "+secrets.BaseRPCURLs, "err", err)
	}

	if len(endpoints) > 0 {
		feed.fallback = newPoolPriceFeed(endpoints)

		logger.Info("the price fallback is enabled", "endpoints", len(endpoints))
	}

	return feed, nil
}

// fallbackEndpoints returns the endpoints for the fallback, or none if it is disabled.
// The errors do not contain the URLs, because they may include API keys.
func fallbackEndpoints(config interface{}) ([]string, error) {
	if config == nil {
		return nil, nil
	}

	list, ok := config.(string)
	if !ok {
		return nil, errors.New("the value is not a string")
	}

	switch strings.ToLower(strings.TrimSpace(list)) {
	case "", baseRPCURLsDisable:
		return nil, nil
	case baseRPCURLsEnable:
		return defaultBaseRPCs, nil
	}

	var (
		endpoints []string
		seen      = make(map[string]bool)
	)

	for i, raw := range strings.Split(list, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}

		parsed, err := url.Parse(raw)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
			return nil, fmt.Errorf("entry %d is not a valid URL", i+1)
		}

		// two URLs of one provider cannot confirm each other
		if host := strings.ToLower(parsed.Hostname()); !seen[host] {
			seen[host] = true

			endpoints = append(endpoints, raw)
		}
	}

	if len(endpoints) < poolQuorum {
		return nil, fmt.Errorf("at least %d different providers are needed", poolQuorum)
	}

	return endpoints, nil
}

func (p *priceFeed) GetPrice(header *types.Header) (*big.Int, error) {
	isPriceOracleFixed := p.forks.At(header.Number).PriceOracleFix

	price, err := p.coinGeckoPrice(isPriceOracleFixed)
	if err == nil {
		return price, nil
	}

	// before the fork the votes are for the price of the previous day, which the fallback does not provide
	if p.fallback == nil || !isPriceOracleFixed || !fallbackAllowed(header.Timestamp) {
		return nil, err
	}

	price, fallbackErr := p.fallbackPrice(header)
	if fallbackErr != nil {
		return nil, fmt.Errorf("%w; fallback: %w", err, fallbackErr)
	}

	return price, nil
}

// fallbackAllowed checks if CoinGecko had enough time to provide a price
func fallbackAllowed(timestamp uint64) bool {
	return timestamp%secondsInADay >= dailyVotingStartTime+fallbackDelay
}

// fallbackPrice returns the pool price, if it is plausible compared to the last accepted price
// and does not split the votes of the day
func (p *priceFeed) fallbackPrice(header *types.Header) (*big.Int, error) {
	day := calcDayNumber(header.Timestamp)

	state, err := p.state()
	if err != nil {
		return nil, fmt.Errorf("get state: %w", err)
	}

	last, ageDays, err := state.lastPrice(day)
	if err != nil {
		return nil, fmt.Errorf("get last accepted price: %w", err)
	}

	if last == nil || last.Sign() <= 0 {
		return nil, errors.New("no accepted price to compare with")
	}

	price, err := p.fallback.price(day * secondsInADay)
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

	// votes cannot be changed: read the newest ones, reading the pool takes some time
	if state, err = p.state(); err != nil {
		return nil, fmt.Errorf("get state: %w", err)
	}

	votes, totalPower, err := state.votes(day)
	if err != nil {
		return nil, fmt.Errorf("get votes: %w", err)
	}

	if splitsVotes(price, votes, totalPower) {
		return nil, fmt.Errorf("pool price %s differs from the prices already voted", price)
	}

	return price, nil
}

// splitsVotes checks if a significant part of the voting power has voted for a price that the
// contract cannot group with the given one, and it is more than the power that agrees with it
func splitsVotes(price *big.Int, votes []priceVote, totalPower *big.Int) bool {
	agree, differ := new(big.Int), new(big.Int)

	for _, vote := range votes {
		if withinBps(price, vote.price, voteGroupBps) {
			agree.Add(agree, vote.power)
		} else {
			differ.Add(differ, vote.power)
		}
	}

	share := new(big.Int).Mul(differ, big.NewInt(100))
	limit := new(big.Int).Mul(totalPower, big.NewInt(conflictPowerPercent))

	return differ.Cmp(agree) > 0 && share.Cmp(limit) >= 0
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
