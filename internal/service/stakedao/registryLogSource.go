package stakedao

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
)

// Registry state/finality always comes from the primary RPC. Only event queries
// use the configured logs RPC. Reconcile every checkpoint/event header before
// RegistryService can persist a range, including ranges with no events.
type registryLogRPC struct {
	registryChainReader
	logs stakeDAORPC
}

func (c *registryLogRPC) FilterLogs(ctx context.Context, query ethereum.FilterQuery) ([]types.Log, error) {
	return c.logs.FilterLogs(ctx, query)
}

func (c *registryLogRPC) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	header, err := c.registryChainReader.HeaderByNumber(ctx, number)
	if err != nil {
		return nil, err
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || (number != nil && number.Sign() >= 0 && header.Number.Cmp(number) != 0) {
		return nil, fmt.Errorf("%w: registry logs primary header invalid", ErrRPCUnavailable)
	}
	// Resolve tags such as finalized on the primary and ask the logs provider
	// for that concrete number. A provider with a different head cannot move it.
	other, err := c.logs.HeaderByNumber(ctx, header.Number)
	if err != nil {
		return nil, fmt.Errorf("%w: registry logs header: %w", ErrRPCUnavailable, err)
	}
	if other == nil || other.Number == nil || other.Number.Cmp(header.Number) != 0 || other.Hash() != header.Hash() {
		return nil, fmt.Errorf("%w: registry logs block hash mismatch", ErrRPCUnavailable)
	}
	return header, nil
}

// This optional source is for full discovery/registry sync only. Bounded gauge
// diagnostics do not open it; their existing shared fee-log budget is separate.
func (s *StakeDAOService) openRegistryLogSource(ctx context.Context, snapshot *types.Header) (registryChainReader, func(), error) {
	noop := func() {}
	if s.feeLogsRPCURL == "" {
		return s.client, noop, nil
	}
	if s.dial == nil {
		return nil, noop, fmt.Errorf("%w: registry logs dialer unavailable", ErrRPCUnavailable)
	}
	source, err := s.dial(ctx, s.feeLogsRPCURL)
	if err != nil {
		return nil, noop, fmt.Errorf("%w: registry logs dial: %w", ErrRPCUnavailable, err)
	}
	if source == nil {
		return nil, noop, fmt.Errorf("%w: registry logs client unavailable", ErrRPCUnavailable)
	}
	success := false
	defer func() {
		if !success {
			source.Close()
		}
	}()
	var observed stakeDAORPC = source
	if s.preparation != nil {
		observed = &calculationRPC{stakeDAORPC: observed, timeout: calculationRPCTimeout}
	}
	if progress := progressFrom(ctx); progress != nil {
		observed = &observedRPC{stakeDAORPC: observed, progress: progress}
	}
	chain, err := observed.ChainID(ctx)
	if err != nil {
		return nil, noop, fmt.Errorf("%w: registry logs chain ID: %w", ErrRPCUnavailable, err)
	}
	if chain == nil || !chain.IsInt64() || chain.Int64() != s.chainID {
		return nil, noop, fmt.Errorf("%w: registry logs chain ID mismatch", ErrRPCUnavailable)
	}
	client := &registryLogRPC{registryChainReader: s.client, logs: observed}
	if snapshot == nil || snapshot.Number == nil {
		return nil, noop, fmt.Errorf("%w: registry logs snapshot unavailable", ErrRPCUnavailable)
	}
	verified, err := client.HeaderByNumber(ctx, snapshot.Number)
	if err != nil {
		return nil, noop, err
	}
	if verified.Hash() != snapshot.Hash() {
		return nil, noop, fmt.Errorf("%w: registry logs snapshot changed", ErrRPCUnavailable)
	}
	success = true
	return client, source.Close, nil
}
