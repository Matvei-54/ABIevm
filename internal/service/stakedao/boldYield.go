package stakedao

import (
	"context"
	"errors"
	"time"

	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

var boldYieldVault = common.HexToAddress("0x543d3ee7cfa494e8ffcc18364d130c8eed4b90ad")
var boldYieldAsset = common.HexToAddress("0xefc6516323fbd28e80b85a497b65a86243a54b3e")

// BOLDYieldReader only reads a previously verified historical observation.
// Implementations must not start discovery, download publications, or call RPC.
// asOfBlock excludes publications confirmed after the pool request's snapshot.
type BOLDYieldReader interface {
	GetHistoricalYield(context.Context, common.Address, uint64) (*dto.StakeDAOHistoricalYield, error)
}

// BOLDResultReader is deliberately separate from the automation's exclusive
// BOLDAutoSession: a pool request never acquires the worker's advisory lease.
type BOLDResultReader interface {
	LatestBOLDResult(context.Context, common.Address, uint64) (*BOLDAutoResult, error)
}

func unavailableBOLDYield(reason string) *dto.StakeDAOHistoricalYield {
	return &dto.StakeDAOHistoricalYield{Status: "unavailable", Source: "stakedao_verified_bold_campaigns", Scope: "historical_additional_rewards", RewardToken: boldRouteToken, Reasons: []string{reason}}
}

func (a *BOLDAutomation) GetHistoricalYield(ctx context.Context, vault common.Address, asOfBlock uint64) (*dto.StakeDAOHistoricalYield, error) {
	if vault != boldYieldVault || asOfBlock == 0 {
		return unavailableBOLDYield("unsupported_bold_yield_request"), nil
	}
	reader, ok := a.store.(BOLDResultReader)
	if !ok {
		return unavailableBOLDYield("bold_yield_storage_reader_unavailable"), nil
	}
	result, err := reader.LatestBOLDResult(ctx, vault, asOfBlock)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return unavailableBOLDYield("no_verified_bold_yield_at_or_before_block"), nil
	}
	c := result.Campaign
	e := c.Allocation
	if result.SnapshotBlock == 0 || result.SnapshotBlock > asOfBlock || result.SnapshotHash == (common.Hash{}) || result.Root == (common.Hash{}) || c.End <= c.Start || c.HistoricalAPR == nil || c.FundingStatus != "verified_router_campaign_funding" || c.AllocationStatus != "historical_estimate_available" || e == nil || e.CampaignID != c.ID || e.Vault != vault || e.Start != c.Start || e.End != c.End || e.SnapshotHash != result.SnapshotHash || e.Publication == nil || e.Publication.Root != result.Root || e.Valuation == nil || e.Valuation.Status != "estimate_available" || e.Valuation.AssetHistory == nil || e.Valuation.AssetHistory.Status != "reconciled" {
		return unavailableBOLDYield("bold_yield_cached_result_invalid"), nil
	}
	apr, err := decimal.NewFromString(*c.HistoricalAPR)
	if err != nil || apr.IsNegative() {
		return unavailableBOLDYield("bold_yield_cached_result_invalid"), nil
	}
	text := apr.String()
	return &dto.StakeDAOHistoricalYield{APR: &text, Status: "historical_estimate_available", Source: "stakedao_verified_bold_campaigns", Scope: "historical_additional_rewards", CampaignID: &c.ID, RewardToken: boldRouteToken, PeriodStart: &c.Start, PeriodEnd: &c.End, SnapshotBlock: &result.SnapshotBlock, SnapshotHash: &result.SnapshotHash, Root: &result.Root, Model: e.Valuation.Model, DistributionURL: e.Publication.DistributionURL, MerkleURL: e.Publication.MerkleURL, Assumptions: append([]string(nil), e.Valuation.Assumptions...)}, nil
}

func boldResultLater(a, b BOLDAutoResult) bool {
	if a.Campaign.End != b.Campaign.End {
		return a.Campaign.End > b.Campaign.End
	}
	if a.SnapshotBlock != b.SnapshotBlock {
		return a.SnapshotBlock > b.SnapshotBlock
	}
	return a.Campaign.ID > b.Campaign.ID
}
func cloneBOLDResult(r BOLDAutoResult) *BOLDAutoResult {
	return &cloneBOLDAutoReport(&BOLDAutoReport{Results: []BOLDAutoResult{r}}).Results[0]
}

func (s *boldMemoryStore) LatestBOLDResult(ctx context.Context, vault common.Address, block uint64) (*BOLDAutoResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if vault != boldYieldVault || block == 0 {
		return nil, nil
	}
	s.resultsMu.RLock()
	defer s.resultsMu.RUnlock()
	var best *BOLDAutoResult
	for _, r := range s.results {
		if r.Campaign.HistoricalAPR == nil || r.SnapshotBlock == 0 || r.SnapshotBlock > block {
			continue
		}
		if best == nil || boldResultLater(r, *best) {
			copy := r
			best = &copy
		}
	}
	if best == nil {
		return nil, nil
	}
	return cloneBOLDResult(*best), nil
}

func (s *StakeDAOService) addBOLDHistoricalYield(ctx context.Context, block uint64, pool *dto.StakeDAOPool) {
	if s.chainID != 1 || pool.Yield == nil || pool.VaultAddress != boldYieldVault || pool.GaugeAddress != boldRouteGauge || pool.AssetAddress != boldYieldAsset {
		return
	}
	component := unavailableBOLDYield("bold_yield_reader_not_configured")
	if s.boldYield != nil {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		found, err := s.boldYield.GetHistoricalYield(readCtx, pool.VaultAddress, block)
		switch {
		case err != nil:
			reason := "bold_yield_read_failed"
			var failure boldCampaignFailure
			if errors.As(err, &failure) {
				reason = string(failure)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				reason = "bold_yield_read_timeout"
			}
			component = unavailableBOLDYield(reason)
		case found != nil:
			component = found
			if component.APR != nil && (component.SnapshotBlock == nil || *component.SnapshotBlock > block || component.PeriodEnd == nil || (s.snapshotTime != 0 && *component.PeriodEnd > s.snapshotTime)) {
				component = unavailableBOLDYield("bold_yield_after_requested_snapshot")
			}
		default:
			component = unavailableBOLDYield("no_verified_bold_yield_at_or_before_block")
		}
	}
	pool.Yield.BOLDHistorical = component
}
