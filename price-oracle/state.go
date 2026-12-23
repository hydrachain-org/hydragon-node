package priceoracle

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/0xPolygon/polygon-edge/consensus/polybft"
	"github.com/0xPolygon/polygon-edge/consensus/polybft/contractsapi"
	"github.com/0xPolygon/polygon-edge/consensus/polybft/wallet"
	"github.com/0xPolygon/polygon-edge/contracts"
	"github.com/0xPolygon/polygon-edge/types"
	"github.com/umbracle/ethgo"
	"github.com/umbracle/ethgo/contract"
)

// PriceOracleState is an interface to interact with the price oracle contract in the chain
type PriceOracleState interface {
	// shouldVote returns does the given address should vote for the given day's price
	shouldVote(
		dayNumber uint64,
	) (shouldVote bool, falseReason string, err error)
	// lastPrice returns the last accepted price and its age in days compared to the given day
	lastPrice(dayNumber uint64) (price *big.Int, ageDays uint64, err error)
	// votes returns the votes of the active validators for the given day and the total voting power
	votes(dayNumber uint64) (votes []priceVote, totalPower *big.Int, err error)
}

type priceVote struct {
	price *big.Int
	power *big.Int
}

// maxPriceAgeDays limits how far back the day of the last accepted price is searched
const maxPriceAgeDays = 30

type priceOracleState struct {
	polybft.SystemState
	priceOracleContract   *contract.Contract
	aprCalculatorContract *contract.Contract
	hydraChainContract    *contract.Contract
}

func newPriceOracleState(
	systemState polybft.SystemState,
	priceOracleAddr types.Address,
	provider contract.Provider,
	validatorAccount *wallet.Account,
) PriceOracleState {
	s := &priceOracleState{SystemState: systemState}

	s.priceOracleContract = contract.NewContract(
		ethgo.Address(priceOracleAddr),
		contractsapi.PriceOracle.Abi, contract.WithProvider(provider),
		contract.WithSender(validatorAccount.Ecdsa),
	)

	s.aprCalculatorContract = contract.NewContract(
		ethgo.Address(contracts.APRCalculatorContract),
		contractsapi.APRCalculator.Abi, contract.WithProvider(provider),
	)

	s.hydraChainContract = contract.NewContract(
		ethgo.Address(contracts.HydraChainContract),
		contractsapi.HydraChain.Abi, contract.WithProvider(provider),
	)

	return s
}

func (p priceOracleState) lastPrice(dayNumber uint64) (*big.Int, uint64, error) {
	price, err := callUint(p.aprCalculatorContract, "latestDailyPrice")
	if err != nil {
		return nil, 0, err
	}

	for age := uint64(1); age < maxPriceAgeDays && age <= dayNumber; age++ {
		dayPrice, err := callUint(p.priceOracleContract, "pricePerDay", new(big.Int).SetUint64(dayNumber-age))
		if err != nil {
			return nil, 0, err
		}

		if dayPrice.Sign() > 0 {
			return price, age, nil
		}
	}

	return price, maxPriceAgeDays, nil
}

func (p priceOracleState) votes(dayNumber uint64) ([]priceVote, *big.Int, error) {
	totalPower, err := callUint(p.hydraChainContract, "getTotalVotingPower")
	if err != nil {
		return nil, nil, err
	}

	rawOutput, err := p.priceOracleContract.Call("getVotesForDay", ethgo.Latest, new(big.Int).SetUint64(dayNumber))
	if err != nil {
		return nil, nil, fmt.Errorf("getVotesForDay: %w", err)
	}

	rawVotes, ok := rawOutput["0"].([]map[string]interface{})
	if !ok {
		return nil, nil, errors.New("failed to decode getVotesForDay result")
	}

	votes := make([]priceVote, 0, len(rawVotes))

	for _, raw := range rawVotes {
		validator, isAddress := raw["validator"].(ethgo.Address)
		price, isNumber := raw["price"].(*big.Int)

		if !isAddress || !isNumber {
			return nil, nil, errors.New("failed to decode a vote")
		}

		power, err := callUint(p.hydraChainContract, "getValidatorPower", validator)
		if err != nil {
			return nil, nil, err
		}

		votes = append(votes, priceVote{price: price, power: power})
	}

	return votes, totalPower, nil
}

func callUint(c *contract.Contract, method string, args ...interface{}) (*big.Int, error) {
	rawOutput, err := c.Call(method, ethgo.Latest, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}

	value, ok := rawOutput["0"].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("failed to decode %s result", method)
	}

	return value, nil
}

func (p priceOracleState) shouldVote(
	dayNumber uint64,
) (bool, string, error) {
	rawOutput, err := p.priceOracleContract.Call("shouldVote", ethgo.Latest, dayNumber)
	if err != nil {
		return false, "", err
	}

	shouldVote, ok := rawOutput["0"].(bool)
	if !ok {
		return false, "", fmt.Errorf("failed to decode shouldVote result")
	}

	if !shouldVote {
		reason, ok := rawOutput["1"].(string)
		if !ok {
			return false, "", fmt.Errorf("failed to decode shouldVote reason")
		}

		return shouldVote, reason, nil
	}

	return shouldVote, "", nil
}

type PriceOracleStateProvider interface {
	GetPriceOracleState(
		header *types.Header,
		validatorAccount *wallet.Account,
	) (PriceOracleState, error)
}

type priceOracleStateProvider struct {
	blockchain blockchainBackend
}

func NewPriceOracleStateProvider(blockchain blockchainBackend) PriceOracleStateProvider {
	return &priceOracleStateProvider{blockchain: blockchain}
}

func (p priceOracleStateProvider) GetPriceOracleState(
	header *types.Header,
	validatorAccount *wallet.Account,
) (PriceOracleState, error) {
	provider, err := p.blockchain.GetStateProviderForBlock(header)
	if err != nil {
		return nil, err
	}

	return newPriceOracleState(
		p.blockchain.GetSystemState(provider),
		contracts.PriceOracleContract,
		provider,
		validatorAccount,
	), nil
}
