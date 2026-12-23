package priceoracle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/umbracle/ethgo"
	"github.com/umbracle/ethgo/contract"

	"github.com/0xPolygon/polygon-edge/blockchain"
	"github.com/0xPolygon/polygon-edge/chain"
	"github.com/0xPolygon/polygon-edge/consensus/polybft/contractsapi"
	"github.com/0xPolygon/polygon-edge/consensus/polybft/validator"
	"github.com/0xPolygon/polygon-edge/contracts"
	"github.com/0xPolygon/polygon-edge/secrets"
	"github.com/0xPolygon/polygon-edge/txrelayer"
	"github.com/0xPolygon/polygon-edge/types"
)

const (
	testDay      = uint64(20810)
	testDayStart = testDay * 86400
	// 0.0227 USD
	testSqrtPrice = "11937000000000000000000"
)

// fakeBase is a Base node with a changing block time and several blocks per second
type fakeBase struct {
	head     uint64
	sqrtAt   func(blockTime uint64) string
	depth    string
	failures atomic.Int32
	calls    atomic.Int32
}

func (f *fakeBase) time(n uint64) uint64 {
	const slowBlocks = 500_000 // 2s blocks first, then 5 blocks per second

	start := testDayStart - 2*86400 - 2*slowBlocks
	if n < slowBlocks {
		return start + 2*n
	}

	return start + 2*slowBlocks + (n-slowBlocks)/5
}

func (f *fakeBase) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)

	if f.failures.Add(-1) >= 0 {
		w.WriteHeader(http.StatusTooManyRequests)

		return
	}

	var req struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}

	_ = json.NewDecoder(r.Body).Decode(&req)

	var result interface{}

	switch req.Method {
	case "eth_getBlockByNumber":
		n := f.head

		if tag := strings.Trim(string(req.Params[0]), `"`); tag != "latest" {
			n, _ = strconv.ParseUint(tag[2:], 16, 64)
		}

		hash := sha256.Sum256([]byte(fmt.Sprint(n)))
		result = map[string]string{"number": hexNumber(n), "timestamp": hexNumber(f.time(n)),
			"hash": "0x" + hex.EncodeToString(hash[:])}
	case "eth_call":
		n, _ := strconv.ParseUint(strings.Trim(string(req.Params[1]), `"`)[2:], 16, 64)
		value, _ := new(big.Int).SetString(f.sqrtAt(f.time(n)), 10)

		if strings.Contains(string(req.Params[0]), getLiquiditySig) {
			value, _ = new(big.Int).SetString(f.depth, 10)
		}

		result = fmt.Sprintf("0x%064x", value)
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": result})
}

func newFakeBase() *fakeBase {
	return &fakeBase{
		head:   500_000 + 5*(2*86400+3600),
		sqrtAt: func(uint64) string { return testSqrtPrice },
		depth:  "158176444428232205",
	}
}

func newTestPool(t *testing.T, nodes ...*fakeBase) *poolPriceFeed {
	t.Helper()

	urls := make([]string, len(nodes))

	for i, node := range nodes {
		server := httptest.NewServer(node)
		t.Cleanup(server.Close)

		urls[i] = server.URL
	}

	pool := newPoolPriceFeed(urls)
	pool.retryWait = time.Millisecond

	return pool
}

func TestPriceFromSqrt(t *testing.T) {
	// real pool reading, 2026-12-23
	sqrtPrice, _ := new(big.Int).SetString("11945299746260453610771", 10)
	require.Equal(t, "2273185", priceFromSqrt(sqrtPrice).String())
}

func TestPoolPrice(t *testing.T) {
	expected := func(sqrt string) string {
		value, _ := new(big.Int).SetString(sqrt, 10)

		return priceFromSqrt(value).String()
	}

	t.Run("two endpoints agree", func(t *testing.T) {
		a, b := newFakeBase(), newFakeBase()
		price, err := newTestPool(t, a, b).price(testDayStart)
		require.NoError(t, err)
		require.Equal(t, expected(testSqrtPrice), price.String())
		require.Less(t, a.calls.Load(), int32(150))
		t.Logf("calls per endpoint: %d", a.calls.Load())
	})

	t.Run("rate limits are retried", func(t *testing.T) {
		a, b := newFakeBase(), newFakeBase()
		a.failures.Store(2)
		_, err := newTestPool(t, a, b).price(testDayStart)
		require.NoError(t, err)
	})

	t.Run("one endpoint is not enough", func(t *testing.T) {
		b := newFakeBase()
		b.failures.Store(1_000_000)
		_, err := newTestPool(t, newFakeBase(), b).price(testDayStart)
		require.ErrorContains(t, err, "agree")
	})

	t.Run("a lying endpoint is outvoted", func(t *testing.T) {
		liar := newFakeBase()
		liar.sqrtAt = func(uint64) string { return "24000000000000000000000" }

		for i := 0; i < 5; i++ {
			price, err := newTestPool(t, newFakeBase(), liar, newFakeBase()).price(testDayStart)
			require.NoError(t, err)
			require.Equal(t, expected(testSqrtPrice), price.String())
		}

		_, err := newTestPool(t, newFakeBase(), liar).price(testDayStart)
		require.ErrorContains(t, err, "agree")
	})

	t.Run("a spike does not move the median", func(t *testing.T) {
		spike := func(at uint64) string {
			// 9 hours of a manipulated price, including midnight
			if at > testDayStart-9*3600 {
				return "24000000000000000000000"
			}

			return testSqrtPrice
		}
		a, b := newFakeBase(), newFakeBase()
		a.sqrtAt, b.sqrtAt = spike, spike
		price, err := newTestPool(t, a, b).price(testDayStart)
		require.NoError(t, err)
		require.Equal(t, expected(testSqrtPrice), price.String())
	})

	t.Run("an empty pool is refused", func(t *testing.T) {
		a, b := newFakeBase(), newFakeBase()
		a.depth, b.depth = "0", "1000000000"
		_, err := newTestPool(t, a, b).price(testDayStart)
		require.ErrorContains(t, err, "too thin")
	})

	t.Run("an endpoint behind midnight is refused", func(t *testing.T) {
		a, b := newFakeBase(), newFakeBase()
		a.head -= 5 * 3700
		b.head = a.head
		_, err := newTestPool(t, a, b).price(testDayStart)
		require.ErrorContains(t, err, "behind")
	})
}

func TestFindBlockIsExact(t *testing.T) {
	node := newFakeBase()
	pool := newTestPool(t, node)
	client := &baseClient{ctx: context.Background(), feed: pool, endpoint: pool.endpoints[0], blocks: map[uint64]baseBlock{}}

	head, err := client.block("latest")
	require.NoError(t, err)
	first, err := client.blockAt(10)
	require.NoError(t, err)

	for _, target := range []uint64{testDayStart, testDayStart - 86399, testDayStart - 2*86400 - 7, first.time} {
		block, err := client.findBlock(first, head, target, 0)
		require.NoError(t, err)
		require.LessOrEqual(t, node.time(block.number), target)
		require.Greater(t, node.time(block.number+1), target)
	}
}

func TestSampleTimes(t *testing.T) {
	a, b := sha256.Sum256([]byte("a")), sha256.Sum256([]byte("b"))
	times := sampleTimes(1000*86400, a[:])
	require.Equal(t, times, sampleTimes(1000*86400, a[:]))
	require.NotEqual(t, times, sampleTimes(1000*86400, b[:]))

	for i, at := range times {
		require.Equal(t, uint64(i), (at-1000*86400)/(86400/poolSamples))
	}
}

type fakeFallback struct {
	value int64
	calls int
}

func (f *fakeFallback) price(uint64) (*big.Int, error) {
	f.calls++

	return big.NewInt(f.value), nil
}

func TestGetPrice(t *testing.T) {
	const (
		withPrice = `{"id":"hydra","symbol":"hydra","market_data":{"current_price":{"usd":0.0226}}}`
		noPrice   = `{"id":"hydra","symbol":"hydra","name":"Hydra"}`
		nullPrice = `{"id":"hydra","market_data":{"current_price":{"usd":null}}}`
		limited   = `{"status":{"error_code":429,"error_message":"rate limit"}}`
	)

	early, tooEarly, late := uint64(40*60), uint64(125*60), uint64(127*60)

	tests := []struct {
		name         string
		status       int
		body         string
		secondsInDay uint64
		pool         int64
		age          uint64
		expected     int64 // 0 means an error
		poolAsked    bool
	}{
		{"CoinGecko price", 200, withPrice, early, 1, 0, 2260000, false},
		{"CoinGecko price wins later too", 200, withPrice, late, 1, 0, 2260000, false},
		{"no price, too early for the pool", 200, noPrice, early, 2270000, 1, 0, false},
		{"no price, still too early", 200, noPrice, tooEarly, 2270000, 1, 0, false},
		{"no price, pool", 200, noPrice, late, 2270000, 1, 2270000, true},
		{"null price, pool", 200, nullPrice, late, 2270000, 1, 2270000, true},
		{"429 waits for CoinGecko", 429, limited, tooEarly, 2270000, 1, 0, false},
		{"429 body with status 200 is an error", 200, limited, tooEarly, 2270000, 1, 0, false},
		{"error with a price body is not trusted", 500, withPrice, early, 1, 1, 0, false},
		{"long outage, pool", 503, "", late, 2270000, 1, 2270000, true},
		{"pool 15% off after a day", 200, noPrice, late, 2840000, 1, 0, true},
		{"pool 15% off after 5 days", 200, noPrice, late, 2840000, 5, 2840000, true},
		{"pool 25% off after a long gap", 200, noPrice, late, 3087000, 30, 3087000, true},
		{"pool 26% off after a long gap", 200, noPrice, late, 3113000, 30, 0, true},
		{"pool zero", 200, noPrice, late, 0, 30, 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			defer func(url string) { coinGeckoURL = url }(coinGeckoURL)
			coinGeckoURL = server.URL

			pool := &fakeFallback{value: tt.pool}
			state := new(MockState)
			state.On("lastPrice", testDay).Return(big.NewInt(2470000), tt.age, nil)
			state.On("votes", testDay).Return([]priceVote{}, big.NewInt(100), nil)

			feed := &priceFeed{
				forks:    &chain.Forks{chain.PriceOracleFix: chain.NewFork(0)},
				fallback: pool,
				state:    func() (PriceOracleState, error) { return state, nil },
			}

			price, err := feed.GetPrice(&types.Header{Number: 1, Timestamp: testDayStart + tt.secondsInDay})
			require.Equal(t, tt.poolAsked, pool.calls > 0)

			if tt.expected == 0 {
				require.Error(t, err)
				require.Nil(t, price)

				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.expected, price.Int64())
		})
	}
}

func TestNewPriceFeed_Endpoints(t *testing.T) {
	const key = "SECRETKEY123"

	tests := []struct {
		name      string
		config    interface{}
		endpoints []string
		logs      string
	}{
		{name: "disabled by default"},
		{name: "empty", config: " "},
		{name: "off", config: "off"},
		{name: "off in capitals", config: " OFF "},
		{name: "on", config: "On", endpoints: defaultBaseRPCs, logs: "enabled"},
		{name: "list", config: " http://a, https://b/x ,http://a", endpoints: []string{"http://a", "https://b/x"}, logs: "enabled"},
		{name: "one endpoint", config: "http://a,http://a", logs: "different providers"},
		{name: "one provider twice", config: "https://a/v2/" + key + ",https://A:443/v2/other", logs: "different providers"},
		{name: "not a string", config: 5, logs: "not a string"},
		{name: "bad escape", config: "https://b,https://a/v2/" + key + "%zz", logs: "entry 2 is not a valid URL"},
		{name: "bad port", config: "https://a:x/" + key + ",https://b", logs: "entry 1 is not a valid URL"},
		{name: "no scheme", config: "a/" + key + ",https://b", logs: "entry 1 is not a valid URL"},
		{name: "other scheme", config: "wss://a/" + key + ",https://b", logs: "entry 1 is not a valid URL"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			extra := map[string]interface{}{secrets.CoinGeckoAPIKey: "key"}
			if tt.config != nil {
				extra[secrets.BaseRPCURLs] = tt.config
			}

			var logs bytes.Buffer

			feed, err := NewPriceFeed(hclog.New(&hclog.LoggerOptions{Output: &logs}),
				&secrets.SecretsManagerConfig{Extra: extra}, &chain.Forks{}, nil)
			require.NoError(t, err, "the fallback must never stop the node")

			fallback := feed.(*priceFeed).fallback //nolint:forcetypeassert
			if tt.endpoints == nil {
				require.Nil(t, fallback)
			} else {
				require.Equal(t, tt.endpoints, fallback.(*poolPriceFeed).endpoints) //nolint:forcetypeassert
			}

			require.Contains(t, logs.String(), tt.logs)
			require.NotContains(t, logs.String(), key)

			if tt.logs == "" {
				require.Empty(t, logs.String())
			}
		})
	}
}

// newVotingOracle returns an oracle that is inside the voting window
func newVotingOracle(t *testing.T, feed PriceFeed, relayer *MockTxRelayer) (*PriceOracle, *blockchain.Event, *time.Time) {
	t.Helper()
	setup()

	now := time.Now().UTC()
	clock := now
	timeNow = func() time.Time { return clock }

	t.Cleanup(func() { timeNow = func() time.Time { return time.Now().UTC() } })

	validators := validator.NewTestValidatorsWithAliases(t, []string{"A"})
	account := validators.GetValidator("A").Account
	header := &types.Header{Number: 5, Timestamp: testDayStart + 3600}

	backend, chainMock := new(MockPolybftBackend), new(MockBlockchainBackend)
	backend.On("GetValidators", mock.Anything, mock.Anything).Return(validators.GetPublicIdentities(), nil)
	chainMock.On("CurrentHeader").Return(header)

	state, provider := new(MockState), new(MockStateProvider)
	state.On("shouldVote", mock.Anything).Return(true, "", nil)
	provider.On("GetPriceOracleState", mock.Anything, mock.Anything).Return(state, nil)

	oracle := &PriceOracle{
		logger: hclog.NewNullLogger(), account: account, blockchain: chainMock, polybftBackend: backend,
		stateProvider: provider, priceFeed: feed, txRelayer: relayer,
	}

	return oracle, &blockchain.Event{NewChain: []*types.Header{header}}, &clock
}

type slowFeed struct {
	calls   atomic.Int32
	release chan struct{}
	err     error
}

func (s *slowFeed) GetPrice(*types.Header) (*big.Int, error) {
	s.calls.Add(1)
	<-s.release

	return big.NewInt(2270000), s.err
}

// attempt does what handleEvent does for a fresh block
func attempt(t *testing.T, o *PriceOracle, ev *blockchain.Event) {
	t.Helper()

	should, err := o.shouldExecuteVote(ev.NewChain[0])
	require.NoError(t, err)

	if should {
		o.startVote(ev.NewChain[0])
	}
}

func TestVoteDoesNotBlockEvents(t *testing.T) {
	feed := &slowFeed{release: make(chan struct{}), err: errors.New("no price")}
	oracle, ev, _ := newVotingOracle(t, feed, new(MockTxRelayer))

	start := time.Now()

	for i := 0; i < 1000; i++ {
		attempt(t, oracle, ev)
	}

	require.Less(t, time.Since(start), 5*time.Second)
	require.Eventually(t, func() bool { return feed.calls.Load() == 1 }, time.Second, time.Millisecond)
	close(feed.release)
	require.Eventually(t, func() bool { return !oracle.voting.Load() }, time.Second, time.Millisecond)
	require.Equal(t, int32(1), feed.calls.Load())
}

func TestFailuresAreNotRetriedEveryBlock(t *testing.T) {
	run := func(oracle *PriceOracle, ev *blockchain.Event, clock *time.Time) {
		// 3 hours, one block per second
		for i := 0; i < 3*3600; i++ {
			attempt(t, oracle, ev)

			for oracle.voting.Load() {
				time.Sleep(10 * time.Microsecond)
			}

			*clock = clock.Add(time.Second)
		}
	}

	t.Run("missing price sends nothing", func(t *testing.T) {
		relayer := new(MockTxRelayer)
		feed := &slowFeed{release: make(chan struct{}), err: errNoPrice}
		close(feed.release)

		oracle, ev, clock := newVotingOracle(t, feed, relayer)
		run(oracle, ev, clock)
		relayer.AssertNotCalled(t, "SendTransaction", mock.Anything, mock.Anything)
		require.LessOrEqual(t, feed.calls.Load(), int32(37))
		require.GreaterOrEqual(t, feed.calls.Load(), int32(35))
	})

	t.Run("reverting votes stop", func(t *testing.T) {
		relayer := new(MockTxRelayer)
		relayer.On("SendTransaction", mock.Anything, mock.Anything).
			Return(&ethgo.Receipt{Status: uint64(types.ReceiptFailed)}, nil)

		feed := &slowFeed{release: make(chan struct{})}
		close(feed.release)

		oracle, ev, clock := newVotingOracle(t, feed, relayer)
		run(oracle, ev, clock)
		relayer.AssertNumberOfCalls(t, "SendTransaction", maxFailedVotes)
		require.True(t, oracle.canAttempt(testDay+1), "the next day starts clean")
	})

	t.Run("failures without a transaction do not use up the day", func(t *testing.T) {
		relayer := new(MockTxRelayer)
		relayer.On("SendTransaction", mock.Anything, mock.Anything).
			Return((*ethgo.Receipt)(nil), errors.New("insufficient funds"))

		feed := &slowFeed{release: make(chan struct{})}
		close(feed.release)

		oracle, ev, clock := newVotingOracle(t, feed, relayer)
		run(oracle, ev, clock)
		require.Greater(t, len(relayer.Calls), 30)
		require.LessOrEqual(t, len(relayer.Calls), 37)
	})

	t.Run("votes without a receipt stop", func(t *testing.T) {
		relayer := new(MockTxRelayer)
		relayer.On("SendTransaction", mock.Anything, mock.Anything).
			Return((*ethgo.Receipt)(nil), fmt.Errorf("%w 0x1", txrelayer.ErrReceiptTimeout))

		feed := &slowFeed{release: make(chan struct{})}
		close(feed.release)

		oracle, ev, clock := newVotingOracle(t, feed, relayer)
		run(oracle, ev, clock)
		relayer.AssertNumberOfCalls(t, "SendTransaction", maxFailedVotes)
	})

	t.Run("a panic does not stop the node", func(t *testing.T) {
		relayer := new(MockTxRelayer)
		relayer.On("SendTransaction", mock.Anything, mock.Anything).Panic("storage closed")

		feed := &slowFeed{release: make(chan struct{})}
		close(feed.release)

		oracle, ev, _ := newVotingOracle(t, feed, relayer)
		attempt(t, oracle, ev)
		require.Eventually(t, func() bool { return !oracle.voting.Load() }, time.Second, time.Millisecond)
		require.False(t, oracle.canAttempt(testDay), "retried later, not at once")
	})

	t.Run("price set while fetching sends nothing", func(t *testing.T) {
		relayer := new(MockTxRelayer)
		feed := &slowFeed{release: make(chan struct{})}
		close(feed.release)

		oracle, ev, _ := newVotingOracle(t, feed, relayer)
		state, provider := new(MockState), new(MockStateProvider)
		state.On("shouldVote", mock.Anything).Return(false, "PRICE_ALREADY_SET", nil)
		provider.On("GetPriceOracleState", mock.Anything, mock.Anything).Return(state, nil)
		oracle.stateProvider = provider

		require.ErrorIs(t, oracle.executeVote(ev.NewChain[0]), errVoteNotNeeded)
		relayer.AssertNotCalled(t, "SendTransaction", mock.Anything, mock.Anything)
	})

	t.Run("successful vote is sent once", func(t *testing.T) {
		relayer := new(MockTxRelayer)
		feed := &slowFeed{release: make(chan struct{})}
		close(feed.release)

		oracle, ev, clock := newVotingOracle(t, feed, relayer)
		event := contractsapi.PriceVotedEvent{Price: big.NewInt(1), Validator: oracle.account.Address(), Day: big.NewInt(1)}
		data, err := event.Encode()
		require.NoError(t, err)
		relayer.On("SendTransaction", mock.Anything, mock.Anything).Return(&ethgo.Receipt{
			Status: uint64(types.ReceiptSuccess),
			Logs:   []*ethgo.Log{{Data: data, Topics: []ethgo.Hash{event.Sig()}}},
		}, nil)
		run(oracle, ev, clock)
		relayer.AssertNumberOfCalls(t, "SendTransaction", 1)
	})
}

func TestSplitsVotes(t *testing.T) {
	vote := func(price, power int64) priceVote {
		return priceVote{price: big.NewInt(price), power: big.NewInt(power)}
	}

	tests := []struct {
		name  string
		votes []priceVote
		split bool
	}{
		{"no votes", nil, false},
		{"same price", []priceVote{vote(2320000, 400)}, false},
		{"0.75% away", []priceVote{vote(2302600, 400)}, false},
		{"CoinGecko voters 1.4% away", []priceVote{vote(2287032, 200), vote(2287032, 200)}, true},
		{"a tiny voter cannot stop the fallback", []priceVote{vote(1, 99)}, false},
		{"a former validator does not count", []priceVote{vote(1, 0)}, false},
		{"most of the power agrees", []priceVote{vote(1, 150), vote(2320000, 151)}, false},
		{"most of the power differs", []priceVote{vote(1, 151), vote(2320000, 150)}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.split, splitsVotes(big.NewInt(2319976), tt.votes, big.NewInt(1000)))
		})
	}
}

func TestFallbackDoesNotSplitVotes(t *testing.T) {
	// CoinGecko published late: others already voted for its price while the pool was being read
	state := new(MockState)
	state.On("lastPrice", testDay).Return(big.NewInt(2332445), uint64(1), nil)
	state.On("votes", testDay).Return([]priceVote{{price: big.NewInt(2287032), power: big.NewInt(600)}},
		big.NewInt(1000), nil)

	feed := &priceFeed{
		fallback: &fakeFallback{value: 2319976},
		state:    func() (PriceOracleState, error) { return state, nil },
	}

	price, err := feed.fallbackPrice(&types.Header{Timestamp: testDayStart + 8000})
	require.ErrorContains(t, err, "already voted")
	require.Nil(t, price)
}

// callProvider answers contract calls by selector
type callProvider map[string]string

func (c callProvider) Call(_ ethgo.Address, input []byte, _ *contract.CallOpts) ([]byte, error) {
	answer, ok := c[hex.EncodeToString(input[:4])]
	if !ok {
		return nil, fmt.Errorf("unexpected call %x", input)
	}

	return hex.DecodeString(answer)
}

func (c callProvider) Txn(ethgo.Address, ethgo.Key, []byte) (contract.Txn, error) {
	return nil, errors.New("not supported")
}

func TestStateReadsVotes(t *testing.T) {
	// getVotesForDay(20810) of the devnet
	const devnetVotes = "000000000000000000000000000000000000000000000000000000000000002000000000000000000000000000000000000000000000000000000000000000040000000000000000000000003c7c505cd3228c0587ba32207c53ba919044c005000000000000000000000000000000000000000000000000000000000022afa1000000000000000000000000548652d62c73f9e436deda6b3fc7a80651633678000000000000000000000000000000000000000000000000000000000022afa10000000000000000000000008ae5a17ab6d803ff46ec84e35f2997186a109dd3000000000000000000000000000000000000000000000000000000000022afa1000000000000000000000000ab146a1b302d3e3cb8092e6b0c38ee00f9518957000000000000000000000000000000000000000000000000000000000022afa1"

	provider := callProvider{
		hex.EncodeToString(contractsapi.PriceOracle.Abi.Methods["getVotesForDay"].ID()):     devnetVotes,
		hex.EncodeToString(contractsapi.HydraChain.Abi.Methods["getTotalVotingPower"].ID()): fmt.Sprintf("%064x", 610),
		hex.EncodeToString(contractsapi.HydraChain.Abi.Methods["getValidatorPower"].ID()):   fmt.Sprintf("%064x", 122),
	}
	state := newPriceOracleState(nil, contracts.PriceOracleContract, provider, validator.NewTestValidator(t, "X", 1).Account)

	votes, total, err := state.votes(testDay)
	require.NoError(t, err)
	require.Equal(t, int64(610), total.Int64())
	require.Len(t, votes, 4)

	for _, vote := range votes {
		require.Equal(t, int64(2273185), vote.price.Int64())
		require.Equal(t, int64(122), vote.power.Int64())
	}
}

func TestEndpointErrorsHideKeys(t *testing.T) {
	pool := newPoolPriceFeed([]string{"http://127.0.0.1:1/v2/secret-key", "http://127.0.0.1:1/v3/secret-key"})
	pool.retryWait = time.Millisecond

	_, err := pool.price(testDayStart)
	require.ErrorContains(t, err, "127.0.0.1:1")
	require.NotContains(t, err.Error(), "secret-key")
}

func TestEndpointAnswersAreNotLoggedAsReceived(t *testing.T) {
	const key = "SECRETKEY123"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"error":{"message":"bad key %s in %s\\n[ERROR] fake line %s"}}`,
			key, r.URL.String(), strings.Repeat("x", 100_000))
	}))
	t.Cleanup(server.Close)

	for _, suffix := range []string{"/v2/" + key, "/?apikey=" + key} {
		pool := newPoolPriceFeed([]string{server.URL + suffix, server.URL + suffix})
		pool.retryWait = time.Millisecond

		_, err := pool.price(testDayStart)
		require.ErrorContains(t, err, "bad key <hidden>")
		require.NotContains(t, err.Error(), key)
		require.NotContains(t, err.Error(), "\n[ERROR]")
		require.Less(t, len(err.Error()), 1000)
	}

	text := safeErrorText("https://a/"+key+"%zz", errors.New("parse https://a/"+key+"%zz"))
	require.NotContains(t, text, key)
}

// TestPoolPriceLive reads the real pool: BASE_LIVE_DAY=<days since epoch> go test -run Live -v ./price-oracle
func TestPoolPriceLive(t *testing.T) {
	day, err := strconv.ParseUint(os.Getenv("BASE_LIVE_DAY"), 10, 64)
	if err != nil {
		t.Skip("BASE_LIVE_DAY is not set")
	}

	price, err := newPoolPriceFeed(defaultBaseRPCs).price(day * 86400)
	require.NoError(t, err)
	t.Logf("day %d pool price: %s", day, price)
}
