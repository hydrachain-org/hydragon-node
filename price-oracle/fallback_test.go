package priceoracle

import (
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

	"github.com/0xPolygon/polygon-edge/blockchain"
	"github.com/0xPolygon/polygon-edge/chain"
	"github.com/0xPolygon/polygon-edge/consensus/polybft/contractsapi"
	"github.com/0xPolygon/polygon-edge/consensus/polybft/validator"
	"github.com/0xPolygon/polygon-edge/secrets"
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

		if strings.Contains(string(req.Params[0]), getLiquidity) {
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

	early, afterNoPrice, late := uint64(40*60), uint64(67*60), uint64(127*60)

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
		{"no price, pool", 200, noPrice, afterNoPrice, 2270000, 1, 2270000, true},
		{"null price, pool", 200, nullPrice, afterNoPrice, 2270000, 1, 2270000, true},
		{"429 waits for CoinGecko", 429, limited, afterNoPrice, 2270000, 1, 0, false},
		{"429 body with status 200 is an error, not a missing price", 200, limited, afterNoPrice, 2270000, 1, 0, false},
		{"error with a price body is not trusted", 500, withPrice, early, 1, 1, 0, false},
		{"long outage, pool", 503, "", late, 2270000, 1, 2270000, true},
		{"pool 20% off after a day", 200, noPrice, late, 2964000, 1, 0, true},
		{"pool 20% off after 5 days", 200, noPrice, late, 2964000, 5, 2964000, true},
		{"pool 50% off after a long gap", 200, noPrice, late, 3705000, 30, 3705000, true},
		{"pool 60% off after a long gap", 200, noPrice, late, 3952000, 30, 0, true},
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
			feed := &priceFeed{
				forks:    &chain.Forks{chain.PriceOracleFix: chain.NewFork(0)},
				fallback: pool,
				lastPrice: func(*types.Header) (*big.Int, uint64, error) {
					return big.NewInt(2470000), tt.age, nil
				},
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
	create := func(urls interface{}) (*priceFeed, error) {
		extra := map[string]interface{}{secrets.CoinGeckoAPIKey: "key"}
		if urls != nil {
			extra[secrets.BaseRPCURLs] = urls
		}

		feed, err := NewPriceFeed(&secrets.SecretsManagerConfig{Extra: extra}, &chain.Forks{}, nil)
		if err != nil {
			return nil, err
		}

		return feed.(*priceFeed), nil //nolint:forcetypeassert
	}

	feed, err := create(nil)
	require.NoError(t, err)
	require.Equal(t, defaultBaseRPCs, feed.fallback.(*poolPriceFeed).endpoints) //nolint:forcetypeassert

	feed, err = create("off")
	require.NoError(t, err)
	require.Nil(t, feed.fallback)

	feed, err = create(" http://a, http://b ,http://a")
	require.NoError(t, err)
	require.Equal(t, []string{"http://a", "http://b"}, feed.fallback.(*poolPriceFeed).endpoints) //nolint:forcetypeassert

	_, err = create("http://a,http://a")
	require.Error(t, err)
	_, err = create(5)
	require.Error(t, err)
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
