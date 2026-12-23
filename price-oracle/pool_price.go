package priceoracle

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"math/rand"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Fallback price source: the Uniswap v4 HYDRA/USDC pool on Base.
//
// CoinGecko has no HYDRA price for days without trades, although the pool still quotes one.
// The price is the median of poolSamples readings spread over the previous UTC day. The reading
// times are derived from the hash of the Base block at 00:00 UTC, so every validator reads the same
// moments, but nobody knows them while the price could still be manipulated.
const (
	poolStateView   = "0xa3c0c9b65bad0b08107aa264b0f3db444b867a71"
	poolID          = "5c4aab526d3d1c138034d03e23413aca77de0bbb23898afe2d1f68e90e744fb3"
	getSlot0Sig     = "c815641c" // getSlot0(bytes32)
	getLiquiditySig = "fa6793d5" // getLiquidity(bytes32)

	poolSamples = 9
	// endpoints that must independently return the same price
	poolQuorum = 2
	// maximum difference between two endpoints, in basis points
	poolAgreementBps = 10
	// maximum distance between a reading time and the block used for it, in seconds
	sampleTolerance = 5
	// minimum in-range USDC depth (6 decimals): below it the quote is meaningless
	minPoolDepthUSDC = 2_000_000_000

	endpointTimeout = 60 * time.Second
	callTimeout     = 8 * time.Second
	callAttempts    = 3
	maxResponseSize = 1 << 20

	maxErrorLength = 200
	// shorter parts of a URL are not API keys
	minHiddenLength = 6
)

var defaultBaseRPCs = []string{
	"https://mainnet.base.org",
	"https://base-rpc.publicnode.com",
	"https://base.drpc.org",
	"https://base-public.nodies.app",
	"https://gateway.tenderly.co/public/base",
}

type poolPriceFeed struct {
	endpoints []string
	client    *http.Client
	retryWait time.Duration
}

func newPoolPriceFeed(endpoints []string) *poolPriceFeed {
	return &poolPriceFeed{
		endpoints: endpoints,
		client:    &http.Client{Timeout: callTimeout},
		retryWait: time.Second,
	}
}

// price returns the USD price (8 decimals) for the UTC day starting at dayStart
func (p *poolPriceFeed) price(dayStart uint64) (*big.Int, error) {
	var errs []error

	prices := make([]*big.Int, 0, len(p.endpoints))

	// a random order spreads the load of all validators over the public endpoints
	for _, i := range rand.Perm(len(p.endpoints)) {
		price, err := p.priceFrom(p.endpoints[i], dayStart)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		matching := 1

		for _, other := range prices {
			if withinBps(price, other, poolAgreementBps) {
				matching++
			}
		}

		if matching >= poolQuorum {
			return price, nil
		}

		prices = append(prices, price)
	}

	return nil, fmt.Errorf("no %d Base endpoints agree on the pool price (answers: %v): %w",
		poolQuorum, prices, errors.Join(errs...))
}

func (p *poolPriceFeed) priceFrom(endpoint string, dayStart uint64) (*big.Int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), endpointTimeout)
	defer cancel()

	c := &baseClient{ctx: ctx, feed: p, endpoint: endpoint, blocks: make(map[uint64]baseBlock)}

	price, err := c.medianPrice(dayStart)
	if err != nil {
		return nil, fmt.Errorf("%s: %s", endpointHost(endpoint), safeErrorText(endpoint, err))
	}

	return price, nil
}

// endpointHost returns only the host, because the rest of the URL may contain an API key
func endpointHost(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "invalid URL"
	}

	return parsed.Host
}

// safeErrorText returns a short error text without the parts of the URL that may be an API key.
// The text can come from the endpoint, so it is not trusted.
func safeErrorText(endpoint string, err error) string {
	parsed, parseErr := url.Parse(endpoint)
	if parseErr != nil {
		return "invalid URL"
	}

	parts := append(strings.Split(parsed.Path, "/"), strings.Split(parsed.EscapedPath(), "/")...)

	for _, values := range parsed.Query() {
		parts = append(parts, values...)
	}

	if parsed.User != nil {
		password, _ := parsed.User.Password()
		parts = append(parts, parsed.User.Username(), password)
	}

	text := err.Error()

	for _, part := range parts {
		if len(part) >= minHiddenLength {
			text = strings.ReplaceAll(text, part, "<hidden>")
		}
	}

	text = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}

		return r
	}, text)

	if runes := []rune(text); len(runes) > maxErrorLength {
		text = string(runes[:maxErrorLength]) + "..."
	}

	return text
}

type baseBlock struct {
	number uint64
	time   uint64
	hash   []byte
}

type baseClient struct {
	ctx      context.Context //nolint:containedctx
	feed     *poolPriceFeed
	endpoint string
	blocks   map[uint64]baseBlock
}

func (c *baseClient) medianPrice(dayStart uint64) (*big.Int, error) {
	head, err := c.block("latest")
	if err != nil {
		return nil, err
	}

	if head.time <= dayStart+sampleTolerance {
		return nil, errors.New("endpoint is behind")
	}

	// lower bound of the searches: a block older than the first reading
	first := dayStart - secondsInADay
	oldest := head

	for step := uint64(100_000); oldest.time > first; step *= 2 {
		if oldest.number <= step {
			return nil, errors.New("start of the day not found")
		}

		if oldest, err = c.blockAt(oldest.number - step); err != nil {
			return nil, err
		}
	}

	// exact block: its hash selects the reading times
	midnight, err := c.findBlock(oldest, head, dayStart, 0)
	if err != nil {
		return nil, err
	}

	prices := make([]*big.Int, 0, poolSamples)

	for _, at := range sampleTimes(first, midnight.hash) {
		block, err := c.findBlock(oldest, midnight, at, sampleTolerance)
		if err != nil {
			return nil, err
		}

		sqrtPrice, err := c.poolCall(getSlot0Sig, block.number)
		if err != nil {
			return nil, err
		}

		liquidity, err := c.poolCall(getLiquiditySig, block.number)
		if err != nil {
			return nil, err
		}

		if depth := poolDepth(liquidity, sqrtPrice); depth.Cmp(big.NewInt(minPoolDepthUSDC)) < 0 {
			return nil, fmt.Errorf("pool is too thin: %s", depth)
		}

		price := priceFromSqrt(sqrtPrice)
		if price.Sign() <= 0 {
			return nil, errors.New("pool returned no price")
		}

		prices = append(prices, price)
	}

	sort.Slice(prices, func(i, j int) bool { return prices[i].Cmp(prices[j]) < 0 })

	return prices[len(prices)/2], nil
}

// sampleTimes picks one moment in each of the poolSamples equal parts of the day starting at first
func sampleTimes(first uint64, seed []byte) []uint64 {
	slot := secondsInADay / poolSamples
	times := make([]uint64, 0, poolSamples)

	for start := first; len(times) < poolSamples; start += slot {
		offset := uint64(binary.BigEndian.Uint16(seed[len(times)*2:])) % slot
		times = append(times, start+offset)
	}

	return times
}

// findBlock returns the last block with a time not after target. With a tolerance it may stop
// at any earlier block that is at most tolerance seconds older. lo.time <= target is required.
func (c *baseClient) findBlock(lo, hi baseBlock, target, tolerance uint64) (baseBlock, error) {
	if lo.time > target {
		return baseBlock{}, errors.New("search range does not contain the target")
	}

	if hi.time <= target {
		return hi, nil
	}

	for i := 0; hi.number-lo.number > 1; i++ {
		if tolerance > 0 && target-lo.time <= tolerance {
			break
		}

		span := hi.number - lo.number
		guess := lo.number + span/2

		// interpolate; every third step bisects, so the search always ends quickly
		if i%3 != 2 {
			guess = lo.number + span*(target-lo.time)/(hi.time-lo.time)
			if guess <= lo.number {
				guess = lo.number + 1
			} else if guess >= hi.number {
				guess = hi.number - 1
			}
		}

		block, err := c.blockAt(guess)
		if err != nil {
			return baseBlock{}, err
		}

		if block.time <= target {
			lo = block
		} else {
			hi = block
		}
	}

	return lo, nil
}

func (c *baseClient) blockAt(number uint64) (baseBlock, error) {
	if block, ok := c.blocks[number]; ok {
		return block, nil
	}

	block, err := c.block(hexNumber(number))
	if err != nil {
		return baseBlock{}, err
	}

	if block.number != number {
		return baseBlock{}, fmt.Errorf("asked for block %d, got %d", number, block.number)
	}

	c.blocks[number] = block

	return block, nil
}

func (c *baseClient) block(tag string) (baseBlock, error) {
	var raw *struct {
		Number    string `json:"number"`
		Timestamp string `json:"timestamp"`
		Hash      string `json:"hash"`
	}

	if err := c.call(&raw, "eth_getBlockByNumber", tag, false); err != nil {
		return baseBlock{}, err
	}

	if raw == nil {
		return baseBlock{}, fmt.Errorf("block %s not found", tag)
	}

	number, err := parseHexNumber(raw.Number)
	if err != nil {
		return baseBlock{}, err
	}

	timestamp, err := parseHexNumber(raw.Timestamp)
	if err != nil {
		return baseBlock{}, err
	}

	hash, err := hex.DecodeString(strings.TrimPrefix(raw.Hash, "0x"))
	if err != nil || len(hash) != 32 {
		return baseBlock{}, fmt.Errorf("invalid block hash %q", raw.Hash)
	}

	return baseBlock{number: number, time: timestamp, hash: hash}, nil
}

// poolDepth returns the in-range USDC depth of the pool: liquidity * sqrtPrice / 2^96
func poolDepth(liquidity, sqrtPrice *big.Int) *big.Int {
	depth := new(big.Int).Mul(liquidity, sqrtPrice)

	return depth.Rsh(depth, 96)
}

// poolCall returns the first word of a StateView answer for the pool
func (c *baseClient) poolCall(sig string, block uint64) (*big.Int, error) {
	var raw string

	args := map[string]string{"to": poolStateView, "data": "0x" + sig + poolID}
	if err := c.call(&raw, "eth_call", args, hexNumber(block)); err != nil {
		return nil, err
	}

	data, err := hex.DecodeString(strings.TrimPrefix(raw, "0x"))
	if err != nil || len(data) < 32 {
		return nil, fmt.Errorf("invalid pool answer %q", raw)
	}

	return new(big.Int).SetBytes(data[:32]), nil
}

func (c *baseClient) call(result interface{}, method string, params ...interface{}) error {
	var err error

	for attempt := 0; attempt < callAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-c.ctx.Done():
				return c.ctx.Err()
			case <-time.After(time.Duration(attempt) * c.feed.retryWait):
			}
		}

		if err = c.callOnce(result, method, params); err == nil {
			return nil
		}
	}

	return fmt.Errorf("%s: %w", method, err)
}

func (c *baseClient) callOnce(result interface{}, method string, params []interface{}) error {
	body, err := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0", "id": 1, "method": method, "params": params,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(c.ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")

	res, err := c.feed.client.Do(req)
	if err != nil {
		// *url.Error repeats the full URL
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return urlErr.Err
		}

		return err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected HTTP status %d", res.StatusCode)
	}

	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}

	if err := json.NewDecoder(io.LimitReader(res.Body, maxResponseSize)).Decode(&answer); err != nil {
		return err
	}

	if answer.Error != nil {
		return errors.New(answer.Error.Message)
	}

	if len(answer.Result) == 0 {
		return errors.New("empty answer")
	}

	return json.Unmarshal(answer.Result, result)
}

// priceFromSqrt converts sqrtPriceX96 (HYDRA 18 decimals / USDC 6 decimals) to USD with 8 decimals:
// (sqrtPrice / 2^96)^2 * 10^12 * 10^8
func priceFromSqrt(sqrtPrice *big.Int) *big.Int {
	price := new(big.Int).Mul(sqrtPrice, sqrtPrice)
	price.Mul(price, new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil))

	return price.Rsh(price, 192)
}

// withinBps checks that a differs from the reference b by at most bps basis points
func withinBps(a, b *big.Int, bps uint64) bool {
	diff := new(big.Int).Sub(a, b)
	diff.Abs(diff).Mul(diff, big.NewInt(10_000))

	return diff.Cmp(new(big.Int).Mul(b, new(big.Int).SetUint64(bps))) <= 0
}

func hexNumber(n uint64) string {
	return "0x" + strconv.FormatUint(n, 16)
}

func parseHexNumber(s string) (uint64, error) {
	return strconv.ParseUint(strings.TrimPrefix(s, "0x"), 16, 64)
}
