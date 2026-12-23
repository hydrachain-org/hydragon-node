package priceoracle

import (
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0xPolygon/polygon-edge/blockchain"
	"github.com/0xPolygon/polygon-edge/chain"
	"github.com/0xPolygon/polygon-edge/consensus"
	"github.com/0xPolygon/polygon-edge/consensus/polybft"
	"github.com/0xPolygon/polygon-edge/consensus/polybft/contractsapi"
	"github.com/0xPolygon/polygon-edge/consensus/polybft/validator"
	"github.com/0xPolygon/polygon-edge/consensus/polybft/wallet"
	"github.com/0xPolygon/polygon-edge/contracts"
	"github.com/0xPolygon/polygon-edge/secrets"
	"github.com/0xPolygon/polygon-edge/state"
	"github.com/0xPolygon/polygon-edge/txrelayer"
	"github.com/0xPolygon/polygon-edge/types"
	"github.com/hashicorp/go-hclog"
	"github.com/umbracle/ethgo"
	"github.com/umbracle/ethgo/contract"
)

var (
	// hasExecutedForDay mapping will indicate when there is no need to vote for a given day
	hasExecutedForDay  = make(map[uint64]bool)
	priceVotedEventABI = contractsapi.PriceOracle.Abi.Events["PriceVoted"]
)

// emit PriceVoted(_price, msg.sender, day);
type voteResult struct {
	price            string
	validatorAddress string
	day              uint64
}

type blockchainBackend interface {
	// CurrentHeader returns the header of blockchain block head
	CurrentHeader() *types.Header
	// GetStateProviderForBlock returns a reference to make queries to the state at 'block'.
	GetStateProviderForBlock(block *types.Header) (contract.Provider, error)
	// GetSystemState creates a new instance of SystemState interface
	GetSystemState(provider contract.Provider) polybft.SystemState
	// SubscribeEvents subscribes to blockchain events
	SubscribeEvents() blockchain.Subscription
	// UnubscribeEvents unsubscribes from blockchain events
	UnubscribeEvents(subscription blockchain.Subscription)
}

// polybftBackend is an interface defining polybft methods needed by fsm and sync tracker
type polybftBackend interface {
	// GetValidators retrieves validator set for the given block
	GetValidators(blockNumber uint64, parents []*types.Header) (validator.AccountSet, error)
}

type PriceOracle struct {
	logger hclog.Logger
	// closeCh is used to signal that the price oracle is stopped
	closeCh        chan struct{}
	blockchain     blockchainBackend
	polybftBackend polybftBackend
	stateProvider  PriceOracleStateProvider
	// key encapsulates ECDSA signing account
	account   *wallet.Account
	priceFeed PriceFeed
	txRelayer txrelayer.TxRelayer

	// voting is set while a vote is being executed in the background
	voting atomic.Bool
	// lock protects hasExecutedForDay and the fields below
	lock sync.Mutex
	// nextAttempt is the earliest time of the next vote after a failed one
	nextAttempt time.Time
	// failedVotes counts the failed vote transactions for failedVotesDay
	failedVotes    int
	failedVotesDay uint64
}

const (
	// retryDelay is the pause after a failed vote. Without it a vote that cannot succeed is sent every block
	retryDelay = 5 * time.Minute
	// maxFailedVotes limits the vote transactions per day that were sent, but did not succeed
	maxFailedVotes = 3
	// voteStuckAfter is the time after which a running vote is reported
	voteStuckAfter = 15 * time.Minute
)

var (
	// errVoteReverted marks a vote transaction that was included in a block, but did not succeed
	errVoteReverted = errors.New("vote transaction failed")
	// errVoteNotNeeded means that the vote became unnecessary while the price was being fetched
	errVoteNotNeeded = errors.New("vote is not needed any more")
)

func NewPriceOracle(
	logger hclog.Logger,
	blockchain *blockchain.Blockchain,
	executor *state.Executor,
	consensus consensus.Consensus,
	jsonRPC string,
	secretsManager secrets.SecretsManager,
	secretsManagerConfig *secrets.SecretsManagerConfig,
	forks *chain.Forks,
) (*PriceOracle, error) {
	polybftConsensus, ok := consensus.(polybftBackend)
	if !ok {
		return nil, fmt.Errorf("consensus must be hydragon")
	}

	// read account
	account, err := wallet.NewAccountFromSecret(secretsManager)
	if err != nil {
		return nil, fmt.Errorf("failed to read account data. Error: %w", err)
	}

	blockchainBackend := polybft.NewBlockchainBackend(executor, blockchain)

	txRelayer, err := getVoteTxRelayer(jsonRPC)
	if err != nil {
		return nil, err
	}

	logger = logger.Named("price-oracle")
	stateProvider := NewPriceOracleStateProvider(blockchainBackend)

	headState := func() (PriceOracleState, error) {
		return stateProvider.GetPriceOracleState(blockchainBackend.CurrentHeader(), account)
	}

	priceFeed, err := NewPriceFeed(logger, secretsManagerConfig, forks, headState)
	if err != nil {
		return nil, err
	}

	return &PriceOracle{
		logger:         logger,
		blockchain:     blockchainBackend,
		stateProvider:  stateProvider,
		priceFeed:      priceFeed,
		polybftBackend: polybftConsensus,
		txRelayer:      txRelayer,
		account:        account,
		closeCh:        make(chan struct{}),
	}, nil
}

func (p *PriceOracle) Start() error {
	p.logger.Info("starting price oracle")

	go p.StartOracleProcess()

	return nil
}

func (p *PriceOracle) StartOracleProcess() {
	newBlockSub := p.blockchain.SubscribeEvents()
	defer p.blockchain.UnubscribeEvents(newBlockSub)

	eventCh := newBlockSub.GetEventCh()

	for {
		select {
		case <-p.closeCh:
			return
		case ev := <-eventCh:
			p.handleEvent(ev)
		}
	}
}

func (p *PriceOracle) Close() error {
	close(p.closeCh)
	p.logger.Info("price oracle stopped")

	return nil
}

func (p *PriceOracle) handleEvent(ev *blockchain.Event) {
	block := ev.NewChain[0]
	p.logger.Debug("received new block notification", "block", block.Number)

	isValidator, err := p.isValidator(block)
	if err != nil {
		p.logger.Error("failed to check if node is validator", "err", err)

		return
	}

	if !isValidator || !p.blockMustBeProcessed(ev) {
		return
	}

	should, err := p.shouldExecuteVote(block)
	if err != nil {
		p.logger.Error("failed to check if vote must be executed:", "error", err)

		return
	}

	if should {
		p.startVote(block)
	}
}

// startVote executes the vote in the background. The events are delivered while blocks are being
// written, so waiting here for a price or a receipt would stop the node from importing blocks.
func (p *PriceOracle) startVote(header *types.Header) {
	if !p.voting.CompareAndSwap(false, true) {
		return
	}

	go func() {
		defer p.voting.Store(false)

		stuck := time.AfterFunc(voteStuckAfter, func() {
			p.logger.Error("the vote is still running, check the local JSON-RPC", "after", voteStuckAfter)
		})
		defer stuck.Stop()

		err := p.safeExecuteVote(header)
		if errors.Is(err, errVoteNotNeeded) {
			p.logger.Info("vote skipped", "reason", err)

			return
		}

		if err != nil {
			p.logger.Error("failed to execute vote", "err", err, "retry in", retryDelay)
			p.registerFailure(calcDayNumber(header.Timestamp), err)

			return
		}

		p.logger.Info("vote executed successfully")
	}()
}

// safeExecuteVote turns a panic into an error: reading the state panics if the storage is closed,
// which can happen when the node is stopped during a vote
func (p *PriceOracle) safeExecuteVote(header *types.Header) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic during the vote: %v", r)
		}
	}()

	return p.executeVote(header)
}

func (p *PriceOracle) registerFailure(day uint64, err error) {
	p.lock.Lock()
	defer p.lock.Unlock()

	p.nextAttempt = timeNow().Add(retryDelay)

	// a transaction without a receipt may still be included later
	if errors.Is(err, errVoteReverted) || errors.Is(err, txrelayer.ErrReceiptTimeout) {
		if p.failedVotesDay != day {
			p.failedVotesDay, p.failedVotes = day, 0
		}

		p.failedVotes++
	}
}

// canAttempt checks if a new vote may be started after the previous failures
func (p *PriceOracle) canAttempt(day uint64) bool {
	if p.voting.Load() {
		return false
	}

	p.lock.Lock()
	defer p.lock.Unlock()

	if p.failedVotesDay == day && p.failedVotes >= maxFailedVotes {
		return false
	}

	return !timeNow().Before(p.nextAttempt)
}

func (p *PriceOracle) markExecuted(day uint64) {
	p.lock.Lock()
	defer p.lock.Unlock()

	hasExecutedForDay[day] = true
}

// shouldExecuteVote verifies that the validator should vote
func (p *PriceOracle) shouldExecuteVote(header *types.Header) (bool, error) {
	// check if the current time is in the voting window
	if !isVotingTime(header.Timestamp) {
		p.logger.Debug("Not currently in voting time window")

		return false, nil
	}

	// check if there is a need to execute the vote
	if p.hasExecutedForDay(header) || !p.canAttempt(calcDayNumber(header.Timestamp)) {
		return false, nil
	}

	// initialize the system state for the given header
	state, err := p.stateProvider.GetPriceOracleState(header, p.account)
	if err != nil {
		return false, fmt.Errorf("get system state: %w", err)
	}

	// then check if the contract is in a proper state to vote
	dayNumber := calcDayNumber(header.Timestamp)

	shouldVote, falseReason, err := state.shouldVote(dayNumber)
	if err != nil {
		return false, err
	}

	if !shouldVote {
		p.logger.Debug("should not vote", "reason", falseReason)

		if falseReason == "PRICE_ALREADY_SET" {
			p.markExecuted(dayNumber)
		}

		return false, nil
	}

	return true, nil
}

func (p *PriceOracle) isValidator(block *types.Header) (bool, error) {
	currentValidators, err := p.polybftBackend.GetValidators(block.Number, nil)
	if err != nil {
		return false, fmt.Errorf(
			"failed to query current validator set, block number %d, error %w",
			block.Number,
			err,
		)
	}

	return currentValidators.ContainsNodeID(p.account.Address().String()), nil
}

// 1. Skip checking older blocks to ensure bulk synchronization remains fast.
// 2. The blockchain notification system can eventually deliver
// stale block notifications or fork blocks. These should be ignored
// 3. Ignore blocks from forks
func (p *PriceOracle) blockMustBeProcessed(ev *blockchain.Event) bool {
	block := ev.NewChain[0]

	return !isBlockOlderThan(block, 2) &&
		block.Number >= p.blockchain.CurrentHeader().Number && (ev.Type != blockchain.EventFork)
}

func (p *PriceOracle) hasExecutedForDay(header *types.Header) bool {
	p.lock.Lock()
	defer p.lock.Unlock()

	return hasExecutedForDay[calcDayNumber(header.Timestamp)]
}

// executeVote get the price from the price feed and votes
func (p *PriceOracle) executeVote(header *types.Header) error {
	price, err := p.priceFeed.GetPrice(header)
	if err != nil {
		return fmt.Errorf("get price: %w", err)
	}

	// the price may have been set while it was being fetched, then the vote would only cost gas
	if err := p.checkVoteStillNeeded(); err != nil {
		return err
	}

	err = p.vote(price)
	if err != nil {
		return fmt.Errorf("vote: failed %w", err)
	}

	p.markExecuted(calcDayNumber(header.Timestamp))

	return nil
}

func (p *PriceOracle) checkVoteStillNeeded() error {
	head := p.blockchain.CurrentHeader()

	state, err := p.stateProvider.GetPriceOracleState(head, p.account)
	if err != nil {
		return fmt.Errorf("get system state: %w", err)
	}

	needed, reason, err := state.shouldVote(calcDayNumber(head.Timestamp))
	if err != nil {
		return err
	}

	if !needed {
		return fmt.Errorf("%w: %s", errVoteNotNeeded, reason)
	}

	return nil
}

func (p *PriceOracle) vote(price *big.Int) error {
	voteFn := &contractsapi.VotePriceOracleFn{
		Price: price,
	}

	input, err := voteFn.EncodeAbi()
	if err != nil {
		return err
	}

	txn := &ethgo.Transaction{
		From:  p.account.Ecdsa.Address(),
		Input: input,
		To:    (*ethgo.Address)(&contracts.PriceOracleContract),
		Gas:   1000000,
	}

	receipt, err := p.txRelayer.SendTransaction(txn, p.account.Ecdsa)
	if err != nil {
		return err
	}

	if receipt.Status != uint64(types.ReceiptSuccess) {
		return errVoteReverted
	}

	result := &voteResult{}
	foundVoteLog := false

	for _, log := range receipt.Logs {
		if priceVotedEventABI.Match(log) {
			event, err := priceVotedEventABI.ParseLog(log)
			if err != nil {
				return fmt.Errorf("failed to parse log: %w", err)
			}

			result.price = event["price"].(*big.Int).String()                     //nolint:forcetypeassert
			result.validatorAddress = event["validator"].(ethgo.Address).String() //nolint:forcetypeassert
			result.day = event["day"].(*big.Int).Uint64()                         //nolint:forcetypeassert

			foundVoteLog = true
		}
	}

	if !foundVoteLog {
		return fmt.Errorf(
			"could not find an appropriate log in the receipt that validates the vote has happened",
		)
	}

	p.logger.Info(
		"[VOTE INFO]",
		"validator", result.validatorAddress,
		"price", result.price,
		"day", result.day,
	)

	return nil
}

const (
	// APIs will give the price for the previous day 35 mins after midnight.
	// So, we configure the vote to start 36 mins after midnight to give it 1 min margin
	dailyVotingStartTime = uint64(36 * 60)                       // 36 minutes in seconds
	dailyVotingEndTime   = dailyVotingStartTime + uint64(3*3600) // 3 hours in seconds
	secondsInADay        = uint64(86400)
)

func isVotingTime(timestamp uint64) bool {
	// Seconds since the start of the day
	secondsInDay := timestamp % 86400

	// Check if the seconds in the day falls between startTimeSeconds and endTimeSeconds
	return secondsInDay >= dailyVotingStartTime && secondsInDay < dailyVotingEndTime
}

// isBlockOlderThan checks if the block is older than the given number of minutes
func isBlockOlderThan(header *types.Header, minutes int64) bool {
	return time.Now().UTC().Unix()-int64(header.Timestamp) > minutes*60 //nolint:gosec
}

func calcDayNumber(timestamp uint64) uint64 {
	return timestamp / secondsInADay
}

func getVoteTxRelayer(rpcEndpoint string) (txrelayer.TxRelayer, error) {
	if rpcEndpoint == "" || strings.Contains(rpcEndpoint, "0.0.0.0") {
		_, port, err := net.SplitHostPort(rpcEndpoint)
		if err == nil {
			rpcEndpoint = fmt.Sprintf("http://%s:%s", "127.0.0.1", port)
		} else {
			rpcEndpoint = txrelayer.DefaultRPCAddress
		}
	}

	return txrelayer.NewTxRelayer(
		txrelayer.WithIPAddress(rpcEndpoint), txrelayer.WithReceiptTimeout(150*time.Millisecond))
}
