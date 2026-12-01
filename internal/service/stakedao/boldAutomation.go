package stakedao

// Automatic BOLD research uses published entitlements, not a vendor APR API.
// It never adds historical estimates to the ordinary pool APR or APY.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ABIevm/internal/rpcclient"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/shopspring/decimal"
)

const boldArtifactBase = "https://raw.githubusercontent.com/stake-dao/merkl-toolkit/main/"
const boldAutoVersion = 1

var ErrBOLDAutoBusy = boldCampaignFailure("bold_automation_busy")
var ErrBOLDAutoStorage = boldCampaignFailure("bold_automation_storage_unavailable")
var ErrBOLDAutoSchema = boldCampaignFailure("bold_automation_schema_unavailable_apply_000003")

type BOLDAutoCheckpoint struct {
	Block uint64      `json:"block"`
	Hash  common.Hash `json:"hash" swaggertype:"string"`
}

type BOLDAutoReport struct {
	Status                string              `json:"status"`
	Running               bool                `json:"running"`
	Storage               string              `json:"storage"`
	IntervalSeconds       int64               `json:"intervalSeconds"`
	CheckedAt             int64               `json:"checkedAt"`
	NextCheckAt           int64               `json:"nextCheckAt"`
	SnapshotTimestamp     uint64              `json:"snapshotTimestamp"`
	SnapshotBlock         uint64              `json:"snapshotBlock"`
	SnapshotHash          common.Hash         `json:"snapshotHash" swaggertype:"string"`
	Root                  common.Hash         `json:"root" swaggertype:"string"`
	RootPublicationStatus string              `json:"rootPublicationStatus"`
	RootChanged           bool                `json:"rootChanged"`
	DiscoveryStartBlock   uint64              `json:"discoveryStartBlock"`
	Cursor                *BOLDAutoCheckpoint `json:"cursor"`
	HasPending            bool                `json:"hasPending"`
	CaughtUp              bool                `json:"caughtUp"`
	Results               []BOLDAutoResult    `json:"results"`
	Reasons               []string            `json:"reasons"`
}
type BOLDAutoResult struct {
	SnapshotBlock uint64             `json:"snapshotBlock"`
	SnapshotHash  common.Hash        `json:"snapshotHash" swaggertype:"string"`
	Root          common.Hash        `json:"root" swaggertype:"string"`
	RPCRequests   int                `json:"rpcRequests"`
	Failures      int                `json:"failures"`
	RetryAfter    int64              `json:"retryAfter"`
	AttemptRoot   common.Hash        `json:"attemptRoot" swaggertype:"string"`
	AttemptedAt   int64              `json:"attemptedAt"`
	Campaign      BOLDCampaignRecord `json:"campaign"`
}

// One lease covers polling, incremental discovery and queue processing across
// processes. Progress and newly discovered campaigns commit atomically.
type BOLDAutoStore interface {
	AcquireBOLD(context.Context) (BOLDAutoSession, error)
}
type BOLDAutoSession interface {
	Load(context.Context) (*BOLDAutoReport, error)
	Save(context.Context, *BOLDAutoReport) error
	SaveDiscovery(context.Context, uint64, RegistryCheckpoint, []BOLDCampaignRecord) error
	ResetDiscovery(context.Context) error
	Pending(context.Context, uint64, int64, common.Hash, int) ([]BOLDAutoResult, error)
	Results(context.Context, int) ([]BOLDAutoResult, error)
	SaveResult(context.Context, BOLDAutoResult) error
	Publication(context.Context, uint64) ([]byte, error)
	SavePublication(context.Context, uint64, []byte) error
	Close() error
}

type boldRound struct {
	Timestamp uint64 `json:"timestamp"`
	Block     uint64 `json:"blockNumber"`
	Sent      bool   `json:"sentOnchain"`
}
type boldUser struct {
	User    common.Address `json:"user" swaggertype:"string"`
	Balance string         `json:"balance"`
	Amount  string         `json:"amount"`
}
type boldDistribution struct {
	Block      uint64 `json:"blockNumber"`
	Timestamp  uint64 `json:"timestamp"`
	Incentives []struct {
		Vault common.Address `json:"vault"`
		Token struct {
			Address  common.Address `json:"address"`
			Decimals int            `json:"decimals"`
		} `json:"token"`
		Distribution struct {
			ID     uint64 `json:"incentiveId"`
			Rate   string `json:"incentivePerSecond"`
			Amount string `json:"amountToDistribute"`
		} `json:"distribution"`
		Users []boldUser `json:"users"`
	} `json:"incentives"`
}
type boldGaugePublication struct {
	Vault   common.Address `json:"vault"`
	Windows []struct {
		ID      uint64 `json:"incentiveId"`
		Start   uint64 `json:"startTimestamp"`
		End     uint64 `json:"endTimestamp"`
		Holders []struct {
			User   common.Address `json:"user"`
			Weight string         `json:"weight"`
		} `json:"holders"`
	} `json:"windows"`
}
type boldClaim struct {
	Amount string        `json:"amount"`
	Proof  []common.Hash `json:"proof"`
}
type boldTree struct {
	Root common.Hash
	BOLD map[common.Address]boldClaim
}
type BOLDPublicationArtifact struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}
type boldAllocationWindow struct {
	Start      uint64      `json:"start"`
	End        uint64      `json:"end"`
	Block      uint64      `json:"block"`
	Timestamp  uint64      `json:"timestamp"`
	ParentRoot common.Hash `json:"parentRoot"`
	Amount     string      `json:"amount"`
	Users      []boldUser  `json:"users"`
}
type boldAllocationProof struct {
	Account common.Address `json:"account"`
	Amount  string         `json:"amount"`
	Proof   []common.Hash  `json:"proof"`
}
type boldAutomaticAllocation struct {
	Version      int                       `json:"version"`
	CampaignID   uint64                    `json:"campaignId"`
	Start        uint64                    `json:"start"`
	End          uint64                    `json:"end"`
	FundedRaw    string                    `json:"fundedRaw"`
	AllocatedRaw string                    `json:"allocatedRaw"`
	Root         common.Hash               `json:"root"`
	Snapshot     uint64                    `json:"snapshot"`
	Windows      []boldAllocationWindow    `json:"windows"`
	Proofs       []boldAllocationProof     `json:"proofs"`
	Sources      []BOLDPublicationArtifact `json:"sources"`
}

// Bounded, fixed-origin downloads. Files are data; no repository code or
// instructions execute. A root is accepted only after historical onchain checks.
type boldPublicationSource struct {
	client     *http.Client
	base       string
	documents  map[string][]byte
	references map[string]BOLDPublicationArtifact
	requests   int
	bytes      int
	rounds     []boldRound
}

func newBOLDPublicationSource() *boldPublicationSource {
	return &boldPublicationSource{client: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("publication redirect rejected") }}, base: boldArtifactBase, documents: map[string][]byte{}, references: map[string]BOLDPublicationArtifact{}}
}
func (s *boldPublicationSource) fetch(ctx context.Context, path string) ([]byte, error) {
	if b, ok := s.documents[path]; ok {
		return b, nil
	}
	if s.requests >= 96 || s.bytes >= 64<<20 {
		return nil, boldCampaignFailure("publication_download_budget_exceeded")
	}
	if strings.Contains(path, "..") || strings.HasPrefix(path, "/") {
		return nil, boldCampaignFailure("publication_path_invalid")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+path, nil)
	if err != nil {
		return nil, boldCampaignFailure("publication_request_invalid")
	}
	s.requests++
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, boldCampaignFailure("publication_download_unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, boldCampaignFailure("publication_artifact_not_found")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, boldCampaignFailure("publication_download_unavailable")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if err != nil {
		return nil, boldCampaignFailure("publication_download_unavailable")
	}
	s.bytes += len(b)
	if len(b) > 8<<20 || s.bytes > 64<<20 {
		return nil, boldCampaignFailure("publication_download_budget_exceeded")
	}
	if err := validateBOLDJSON(b); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	s.references[path] = BOLDPublicationArtifact{URL: s.base + path, SHA256: hex.EncodeToString(sum[:])}
	s.documents[path] = b
	return b, nil
}
func validateBOLDJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	tokens := 0
	var walk func(int) error
	walk = func(depth int) error {
		tokens++
		if depth > 32 || tokens > 1000000 {
			return boldCampaignFailure("publication_json_limit_exceeded")
		}
		t, err := d.Token()
		if err != nil {
			return boldCampaignFailure("publication_json_invalid")
		}
		delim, ok := t.(json.Delim)
		if !ok {
			return nil
		}
		if delim == '{' {
			seen := map[string]bool{}
			for d.More() {
				key, err := d.Token()
				name, ok := key.(string)
				if err != nil || !ok || seen[name] {
					return boldCampaignFailure("publication_duplicate_json_key")
				}
				seen[name] = true
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		} else if delim == '[' {
			for d.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		} else {
			return boldCampaignFailure("publication_json_invalid")
		}
		_, err = d.Token()
		return err
	}
	if err := walk(0); err != nil {
		return boldCampaignFailure("publication_json_invalid_or_duplicate")
	}
	if _, err := d.Token(); err != io.EOF {
		return boldCampaignFailure("publication_json_invalid")
	}
	return nil
}
func (s *boldPublicationSource) index(ctx context.Context) ([]boldRound, error) {
	if s.rounds != nil {
		return s.rounds, nil
	}
	b, err := s.fetch(ctx, "data/distribution.json")
	if err != nil {
		return nil, err
	}
	var rounds []boldRound
	if json.Unmarshal(b, &rounds) != nil || len(rounds) == 0 || len(rounds) > 25000 {
		return nil, boldCampaignFailure("publication_index_invalid")
	}
	for i, r := range rounds {
		if r.Timestamp == 0 || r.Block == 0 || (i > 0 && (r.Timestamp <= rounds[i-1].Timestamp || r.Block <= rounds[i-1].Block)) {
			return nil, boldCampaignFailure("publication_index_invalid")
		}
	}
	s.rounds = rounds
	return rounds, nil
}
func boldRoundPath(t uint64, name string) string {
	return "data/distributions/" + strconv.FormatUint(t, 10) + "/" + name
}

// Rebuilding the entire ordered tree proves completeness, including absence of
// a prior BOLD leaf. Inclusion proofs alone cannot prove a zero baseline.
func decodeBOLDTree(raw []byte) (*boldTree, error) {
	var outer struct {
		Root   common.Hash     `json:"merkleRoot"`
		Claims json.RawMessage `json:"claims"`
	}
	if json.Unmarshal(raw, &outer) != nil || outer.Root == (common.Hash{}) {
		return nil, boldCampaignFailure("publication_tree_invalid")
	}
	result := &boldTree{Root: outer.Root, BOLD: map[common.Address]boldClaim{}}
	leaves := []common.Hash{}
	seen := map[common.Address]bool{}
	d := json.NewDecoder(bytes.NewReader(outer.Claims))
	opening, err := d.Token()
	if err != nil || opening != json.Delim('{') {
		return nil, boldCampaignFailure("publication_tree_invalid")
	}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || !common.IsHexAddress(name) {
			return nil, boldCampaignFailure("publication_tree_invalid")
		}
		account := common.HexToAddress(name)
		if account == (common.Address{}) || seen[account] {
			return nil, boldCampaignFailure("publication_tree_duplicate_account")
		}
		seen[account] = true
		var claim struct {
			Tokens json.RawMessage `json:"tokens"`
		}
		if d.Decode(&claim) != nil {
			return nil, boldCampaignFailure("publication_tree_invalid")
		}
		td := json.NewDecoder(bytes.NewReader(claim.Tokens))
		opening, err = td.Token()
		if err != nil || opening != json.Delim('{') {
			return nil, boldCampaignFailure("publication_tree_invalid")
		}
		tokens := map[common.Address]bool{}
		for td.More() {
			key, err := td.Token()
			name, ok := key.(string)
			if err != nil || !ok || !common.IsHexAddress(name) {
				return nil, boldCampaignFailure("publication_tree_invalid")
			}
			token := common.HexToAddress(name)
			if token == (common.Address{}) || tokens[token] {
				return nil, boldCampaignFailure("publication_tree_duplicate_token")
			}
			tokens[token] = true
			var c boldClaim
			if td.Decode(&c) != nil {
				return nil, boldCampaignFailure("publication_tree_invalid")
			}
			n, err := boldPublicationUint(c.Amount)
			if err != nil || len(c.Proof) > 32 {
				return nil, boldCampaignFailure("publication_tree_proof_invalid")
			}
			packed := make([]byte, 96)
			copy(packed[12:32], account.Bytes())
			copy(packed[44:64], token.Bytes())
			n.FillBytes(packed[64:])
			leaf := crypto.Keccak256Hash(crypto.Keccak256(packed))
			node := leaf
			for _, sibling := range c.Proof {
				if bytes.Compare(node[:], sibling[:]) < 0 {
					node = crypto.Keccak256Hash(node[:], sibling[:])
				} else {
					node = crypto.Keccak256Hash(sibling[:], node[:])
				}
			}
			if node != outer.Root {
				return nil, boldCampaignFailure("publication_tree_proof_invalid")
			}
			leaves = append(leaves, leaf)
			if len(leaves) > 50000 {
				return nil, boldCampaignFailure("publication_tree_leaf_limit")
			}
			if token == boldRouteToken {
				result.BOLD[account] = c
			}
		}
		if _, err := td.Token(); err != nil {
			return nil, boldCampaignFailure("publication_tree_invalid")
		}
	}
	if len(leaves) == 0 {
		return nil, boldCampaignFailure("publication_tree_invalid")
	}
	for len(leaves) > 1 {
		next := []common.Hash{}
		for i := 0; i < len(leaves); i += 2 {
			if i+1 == len(leaves) {
				next = append(next, leaves[i])
				continue
			}
			a, b := leaves[i], leaves[i+1]
			if bytes.Compare(a[:], b[:]) > 0 {
				a, b = b, a
			}
			next = append(next, crypto.Keccak256Hash(a[:], b[:]))
		}
		leaves = next
	}
	if leaves[0] != outer.Root {
		return nil, boldCampaignFailure("publication_tree_incomplete")
	}
	return result, nil
}

func verifyBOLDRoundDelta(before, after *boldTree, dist *boldDistribution) error {
	changes := map[common.Address]*big.Int{}
	for _, item := range dist.Incentives {
		if item.Token.Address != boldRouteToken {
			continue
		}
		if item.Token.Decimals != 18 || len(item.Users) == 0 || len(item.Users) > 10000 {
			return boldCampaignFailure("publication_bold_distribution_invalid")
		}
		total := new(big.Int)
		seen := map[common.Address]bool{}
		for _, u := range item.Users {
			n, err := boldPublicationUint(u.Amount)
			if err != nil || u.User == (common.Address{}) || seen[u.User] {
				return boldCampaignFailure("publication_bold_distribution_invalid")
			}
			seen[u.User] = true
			total.Add(total, n)
			if changes[u.User] == nil {
				changes[u.User] = new(big.Int)
			}
			changes[u.User].Add(changes[u.User], n)
		}
		n, err := boldPublicationUint(item.Distribution.Amount)
		if err != nil || total.Cmp(n) != 0 {
			return boldCampaignFailure("publication_bold_payout_sum_mismatch")
		}
	}
	accounts := map[common.Address]bool{}
	for a := range before.BOLD {
		accounts[a] = true
	}
	for a := range after.BOLD {
		accounts[a] = true
	}
	for a := range changes {
		accounts[a] = true
	}
	for a := range accounts {
		prev, next := new(big.Int), new(big.Int)
		if p, ok := before.BOLD[a]; ok {
			prev, _ = boldPublicationUint(p.Amount)
		}
		if p, ok := after.BOLD[a]; ok {
			next, _ = boldPublicationUint(p.Amount)
		}
		expected := changes[a]
		if expected == nil {
			expected = new(big.Int)
		}
		if new(big.Int).Sub(next, prev).Cmp(expected) != 0 {
			return boldCampaignFailure("publication_bold_delta_or_recovery_unsupported")
		}
	}
	return nil
}

func (s *boldPublicationSource) prepare(ctx context.Context, c BOLDCampaignRecord, head uint64) (*boldAutomaticAllocation, error) {
	rounds, err := s.index(ctx)
	if err != nil {
		return nil, err
	}
	b := &boldAutomaticAllocation{Version: boldAutoVersion, CampaignID: c.ID, Start: c.Start, End: c.End, FundedRaw: c.AmountRaw, Windows: []boldAllocationWindow{}, Proofs: []boldAllocationProof{}}
	funded, err := boldPublicationUint(c.AmountRaw)
	if err != nil || c.End <= c.Start {
		return nil, boldCampaignFailure("publication_campaign_invalid")
	}
	rate := new(big.Int).Div(funded, new(big.Int).SetUint64(c.End-c.Start))
	nextStart := c.Start
	allocated := new(big.Int)
	recipients := map[common.Address]bool{}
	inspected := 0
	for i, round := range rounds {
		if round.Block < c.CreationBlock || round.Block > head || !round.Sent {
			continue
		}
		inspected++
		if inspected > 16 {
			return nil, boldCampaignFailure("publication_campaign_window_search_limit")
		}
		gaugeRaw, err := s.fetch(ctx, boldRoundPath(round.Timestamp, "gauges/"+common.HexToAddress("0x543d3ee7cfa494e8ffcc18364d130c8eed4b90ad").Hex()+".json"))
		if errors.Is(err, boldCampaignFailure("publication_artifact_not_found")) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var gauge boldGaugePublication
		if json.Unmarshal(gaugeRaw, &gauge) != nil || gauge.Vault != common.HexToAddress("0x543d3ee7cfa494e8ffcc18364d130c8eed4b90ad") {
			return nil, boldCampaignFailure("publication_gauge_identity_mismatch")
		}
		matches := 0
		var window boldAllocationWindow
		for _, w := range gauge.Windows {
			if w.ID != c.ID {
				continue
			}
			matches++
			if w.Start != nextStart || w.End <= w.Start || w.End > c.End || w.End > round.Timestamp {
				return nil, boldCampaignFailure("publication_campaign_window_gap_or_overlap")
			}
			window = boldAllocationWindow{Start: w.Start, End: w.End, Block: round.Block, Timestamp: round.Timestamp}
			// Original direct-vault TWAB model. Expanded wrapper/debt/recovery models
			// require their own reviewed attribution and fail closed below.
			for _, h := range w.Holders {
				window.Users = append(window.Users, boldUser{User: h.User, Balance: h.Weight})
			}
		}
		if matches == 0 {
			continue
		}
		if matches != 1 || i == 0 {
			return nil, boldCampaignFailure("publication_campaign_window_ambiguous")
		}
		raw, err := s.fetch(ctx, boldRoundPath(round.Timestamp, "distribution.json"))
		if err != nil {
			return nil, err
		}
		var dist boldDistribution
		if json.Unmarshal(raw, &dist) != nil || dist.Block != round.Block || dist.Timestamp != round.Timestamp {
			return nil, boldCampaignFailure("publication_distribution_identity_mismatch")
		}
		selected := 0
		for _, item := range dist.Incentives {
			if item.Distribution.ID != c.ID {
				continue
			}
			selected++
			if item.Vault != gauge.Vault || item.Token.Address != boldRouteToken || item.Token.Decimals != 18 || item.Distribution.Rate != rate.String() || len(item.Users) != len(window.Users) {
				return nil, boldCampaignFailure("publication_attribution_model_unsupported")
			}
			expected := new(big.Int).Mul(rate, new(big.Int).SetUint64(window.End-window.Start))
			if item.Distribution.Amount != expected.String() {
				return nil, boldCampaignFailure("publication_campaign_amount_mismatch")
			}
			sumWeight := new(big.Int)
			seen := map[common.Address]bool{}
			for j, u := range item.Users {
				if u.User == (common.Address{}) || seen[u.User] || u.User != window.Users[j].User || u.Balance != window.Users[j].Balance {
					return nil, boldCampaignFailure("publication_attribution_model_unsupported")
				}
				seen[u.User] = true
				w, err := boldPublicationUint(u.Balance)
				if err != nil || w.Sign() <= 0 {
					return nil, boldCampaignFailure("publication_no_eligible_capital")
				}
				sumWeight.Add(sumWeight, w)
			}
			used := new(big.Int)
			for j, u := range item.Users {
				w, _ := boldPublicationUint(u.Balance)
				want := new(big.Int).Div(new(big.Int).Mul(expected, w), sumWeight)
				if j == len(item.Users)-1 {
					want.Sub(expected, used)
				}
				n, err := boldPublicationUint(u.Amount)
				if err != nil || n.Cmp(want) != 0 {
					return nil, boldCampaignFailure("publication_payout_arithmetic_mismatch")
				}
				used.Add(used, n)
				recipients[u.User] = true
			}
			window.Users = item.Users
			window.Amount = expected.String()
			allocated.Add(allocated, expected)
		}
		if selected != 1 {
			return nil, boldCampaignFailure("publication_campaign_missing_or_ambiguous")
		}
		beforeRaw, err := s.fetch(ctx, boldRoundPath(rounds[i-1].Timestamp, "merkle.json"))
		if err != nil {
			return nil, err
		}
		afterRaw, err := s.fetch(ctx, boldRoundPath(round.Timestamp, "merkle.json"))
		if err != nil {
			return nil, err
		}
		before, err := decodeBOLDTree(beforeRaw)
		if err != nil {
			return nil, err
		}
		after, err := decodeBOLDTree(afterRaw)
		if err != nil {
			return nil, err
		}
		if err := verifyBOLDRoundDelta(before, after, &dist); err != nil {
			return nil, err
		}
		window.ParentRoot = before.Root
		b.Windows = append(b.Windows, window)
		nextStart = window.End
		if nextStart != c.End {
			continue
		}
		b.Root = after.Root
		b.Snapshot = head
		if i+1 < len(rounds) && rounds[i+1].Block <= head {
			b.Snapshot = rounds[i+1].Block
		}
		for a := range recipients {
			claim, ok := after.BOLD[a]
			if !ok {
				return nil, boldCampaignFailure("publication_recipient_missing")
			}
			b.Proofs = append(b.Proofs, boldAllocationProof{Account: a, Amount: claim.Amount, Proof: claim.Proof})
		}
		sort.Slice(b.Proofs, func(i, j int) bool { return bytes.Compare(b.Proofs[i].Account[:], b.Proofs[j].Account[:]) < 0 })
		b.AllocatedRaw = allocated.String()
		for _, ref := range s.references {
			b.Sources = append(b.Sources, ref)
		}
		sort.Slice(b.Sources, func(i, j int) bool { return b.Sources[i].URL < b.Sources[j].URL })
		return b, nil
	}
	return nil, boldCampaignFailure("publication_complete_campaign_not_yet_published")
}

func validateBOLDAutomaticAllocation(b *boldAutomaticAllocation, c BOLDCampaignRecord) error {
	if b.Version != boldAutoVersion || b.CampaignID != c.ID || b.Start != c.Start || b.End != c.End || b.FundedRaw != c.AmountRaw || b.Root == (common.Hash{}) || b.Snapshot < c.CreationBlock || len(b.Windows) == 0 || len(b.Windows) > 16 || len(b.Proofs) == 0 || len(b.Proofs) > 10000 || len(b.Sources) == 0 || len(b.Sources) > 96 {
		return boldCampaignFailure("cached_publication_identity_invalid")
	}
	funded, err := boldPublicationUint(c.AmountRaw)
	if err != nil || c.End <= c.Start {
		return boldCampaignFailure("cached_publication_identity_invalid")
	}
	rate := new(big.Int).Div(funded, new(big.Int).SetUint64(c.End-c.Start))
	total := new(big.Int)
	until := c.Start
	recipients := map[common.Address]*big.Int{}
	for _, w := range b.Windows {
		if w.Start != until || w.End <= w.Start || w.End > c.End || w.Block > b.Snapshot || w.Block < c.CreationBlock || w.ParentRoot == (common.Hash{}) || len(w.Users) == 0 || len(w.Users) > 10000 {
			return boldCampaignFailure("cached_publication_window_invalid")
		}
		until = w.End
		expected := new(big.Int).Mul(rate, new(big.Int).SetUint64(w.End-w.Start))
		if expected.String() != w.Amount {
			return boldCampaignFailure("cached_publication_amount_invalid")
		}
		total.Add(total, expected)
		weights := new(big.Int)
		seen := map[common.Address]bool{}
		for _, u := range w.Users {
			weight, err := boldPublicationUint(u.Balance)
			if err != nil || weight.Sign() <= 0 || u.User == (common.Address{}) || seen[u.User] {
				return boldCampaignFailure("cached_publication_weight_invalid")
			}
			seen[u.User] = true
			weights.Add(weights, weight)
		}
		used := new(big.Int)
		for i, u := range w.Users {
			weight, _ := boldPublicationUint(u.Balance)
			expectedAmount := new(big.Int).Div(new(big.Int).Mul(expected, weight), weights)
			if i == len(w.Users)-1 {
				expectedAmount.Sub(expected, used)
			}
			n, err := boldPublicationUint(u.Amount)
			if err != nil || n.Cmp(expectedAmount) != 0 {
				return boldCampaignFailure("cached_publication_payout_invalid")
			}
			used.Add(used, n)
			if recipients[u.User] == nil {
				recipients[u.User] = new(big.Int)
			}
			recipients[u.User].Add(recipients[u.User], n)
		}
	}
	if until != c.End || total.String() != b.AllocatedRaw || total.Sign() <= 0 || len(recipients) != len(b.Proofs) {
		return boldCampaignFailure("cached_publication_coverage_invalid")
	}
	seen := map[common.Address]bool{}
	for _, p := range b.Proofs {
		n, err := boldPublicationUint(p.Amount)
		if err != nil || recipients[p.Account] == nil || seen[p.Account] || n.Cmp(recipients[p.Account]) < 0 || len(p.Proof) > 32 || !VerifyBOLDClaimProof(b.Root, p.Account, boldRouteToken, n, p.Proof) {
			return boldCampaignFailure("cached_publication_proof_invalid")
		}
		seen[p.Account] = true
	}
	for _, s := range b.Sources {
		hash, err := hex.DecodeString(s.SHA256)
		if err != nil || len(hash) != 32 || !strings.HasPrefix(s.URL, boldArtifactBase+"data/") {
			return boldCampaignFailure("cached_publication_source_invalid")
		}
	}
	return nil
}
func (b *boldAutomaticAllocation) provider(ctx context.Context, run *boldResearchRun, r BOLDCampaignReport, c BOLDCampaignRecord) (BOLDAllocationEvidence, error) {
	e := BOLDAllocationEvidence{CampaignID: c.ID, SnapshotHash: r.BlockHash, Vault: r.Vault, Start: c.Start, End: c.End}
	if err := validateBOLDAutomaticAllocation(b, c); err != nil {
		return e, err
	}
	if r.Root != b.Root || r.BlockNumber != b.Snapshot || r.Gauge != boldRouteGauge || r.Token != boldRouteToken || r.Vault != common.HexToAddress("0x543d3ee7cfa494e8ffcc18364d130c8eed4b90ad") || c.FundingStatus != "verified_router_campaign_funding" {
		return e, boldCampaignFailure("publication_root_not_confirmed_at_snapshot")
	}
	// Confirm the baseline for every payout window against chain state before
	// generation of that publication; sentOnchain in GitHub is not chain evidence.
	for _, w := range b.Windows {
		if run.report.RPCRequests >= boldHistoricalReadLimit-1 {
			return e, boldCampaignFailure("bold_campaign_rpc_budget_exceeded")
		}
		header, err := run.header(ctx, run.owner.state.HeaderByNumber, w.Block)
		if err != nil {
			return e, err
		}
		if header.Time != w.Timestamp || header.Time > r.BlockTimestamp || len(run.anchors) >= 16 {
			return e, boldCampaignFailure("publication_historical_anchor_invalid")
		}
		run.anchors[w.Block] = header.Hash()
		values, err := run.batchAt(ctx, w.Block, []snapshotRead{readContract(boldCampaignDistributor, boldCampaignResearchABI, "root")})
		if err != nil {
			return e, boldCampaignFailure("publication_parent_state_unavailable")
		}
		if len(values[0]) != 1 || values[0][0] != [32]byte(w.ParentRoot) {
			return e, boldCampaignFailure("publication_parent_root_not_confirmed")
		}
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return e, boldCampaignFailure("publication_evidence_invalid")
	}
	sum := sha256.Sum256(raw)
	e.NetRewardRaw = b.AllocatedRaw
	e.EvidenceHash = common.Hash(sum)
	e.RulesReference = "verified_published_direct_vault_twab_windows_and_full_bold_cumulative_deltas"
	amount, _ := boldPublicationUint(b.AllocatedRaw)
	last := b.Windows[len(b.Windows)-1]
	e.Publication = &BOLDPublicationEvidence{Status: "verified_historical_roots_full_tree_deltas_and_recipient_proofs", Root: b.Root, AllocatedAmount: decimal.NewFromBigInt(amount, -18).String(), Recipients: len(b.Proofs), ProofsVerified: len(b.Proofs), Scope: "vault_beneficiary_earned_entitlements_not_claimed_transfers", DistributionURL: boldArtifactBase + boldRoundPath(last.Timestamp, "distribution.json"), MerkleURL: boldArtifactBase + boldRoundPath(last.Timestamp, "merkle.json"), Artifacts: b.Sources}
	return e, nil
}

// One worker is shared by the scheduler and Swagger. With DATABASE_URL, the
// same RegistryPostgres pool implements the lease and durable queue/cache.
type BOLDAutomation struct {
	store     BOLDAutoStore
	interval  time.Duration
	tick      sync.Mutex
	statusMu  sync.RWMutex
	report    *BOLDAutoReport
	running   atomic.Bool
	readers   func(context.Context) (BOLDCampaignStateReader, BOLDCampaignLogReader, func(), error)
	source    func() *boldPublicationSource
	now       func() time.Time
	configErr error
	wake      chan struct{}
}

func NewBOLDAutomation(store BOLDAutoStore) *BOLDAutomation {
	if store == nil {
		store = newBOLDMemoryStore()
	}
	interval := time.Hour
	var configErr error
	if text := strings.TrimSpace(os.Getenv("STAKEDAO_BOLD_POLL_INTERVAL")); text != "" {
		if d, err := time.ParseDuration(text); err == nil && d >= time.Hour && d <= 24*time.Hour {
			interval = d
		} else {
			configErr = boldCampaignFailure("bold_poll_interval_invalid_use_1h_to_24h")
		}
	}
	return &BOLDAutomation{store: store, interval: interval, report: &BOLDAutoReport{Status: "not_checked", IntervalSeconds: int64(interval / time.Second), Results: []BOLDAutoResult{}, Reasons: []string{}}, readers: openBOLDAutoReaders, source: newBOLDPublicationSource, now: time.Now, configErr: configErr, wake: make(chan struct{}, 1)}
}
func openBOLDAutoReaders(ctx context.Context) (BOLDCampaignStateReader, BOLDCampaignLogReader, func(), error) {
	stateURL, logsURL := strings.TrimSpace(os.Getenv("STAKEDAO_ETHEREUM_RPC_URL")), strings.TrimSpace(os.Getenv("STAKEDAO_ETHEREUM_LOGS_RPC_URL"))
	if stateURL == "" {
		return nil, nil, nil, ErrBOLDCampaignRPCConfig
	}
	state, err := rpcclient.DialContext(ctx, stateURL)
	if err != nil {
		return nil, nil, nil, boldCampaignFailure("bold_campaign_state_rpc_unavailable")
	}
	logs := state
	if logsURL != "" && logsURL != stateURL {
		logs, err = rpcclient.DialContext(ctx, logsURL)
		if err != nil {
			state.Close()
			return nil, nil, nil, boldCampaignFailure("bold_campaign_logs_rpc_unavailable")
		}
	}
	return state, logs, func() {
		if logs != state {
			logs.Close()
		}
		state.Close()
	}, nil
}
func cloneBOLDAutoReport(r *BOLDAutoReport) *BOLDAutoReport {
	raw, _ := json.Marshal(r)
	var out BOLDAutoReport
	_ = json.Unmarshal(raw, &out)
	return &out
}
func (a *BOLDAutomation) Status() *BOLDAutoReport {
	a.statusMu.RLock()
	defer a.statusMu.RUnlock()
	r := cloneBOLDAutoReport(a.report)
	r.Running = a.running.Load()
	return r
}
func (a *BOLDAutomation) publish(r *BOLDAutoReport) {
	a.statusMu.Lock()
	a.report = cloneBOLDAutoReport(r)
	a.statusMu.Unlock()
}

// Run stops with the server context. A failed cycle never advances discovery
// over a failed range and does not erase previously verified historical APRs.
func (a *BOLDAutomation) Run(ctx context.Context) {
	if strings.TrimSpace(os.Getenv("STAKEDAO_ETHEREUM_RPC_URL")) == "" || ctx.Err() != nil {
		return
	}
	slog.Info("StakeDAO BOLD automation", "event", "started", "interval", a.interval.String())
	check := func() {
		report, err := a.Refresh(ctx)
		if err != nil {
			slog.Warn("StakeDAO BOLD automation", "reason", BOLDCampaignFailureReason(err))
		} else {
			slog.Info("StakeDAO BOLD automation", "status", report.Status, "block", report.SnapshotBlock, "root", report.Root.Hex(), "results", len(report.Results))
		}
	}
	check()
	for {
		delay := time.Until(time.Unix(a.Status().NextCheckAt, 0))
		if delay < time.Minute {
			delay = time.Minute
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-a.wake:
			timer.Stop()
			continue
		case <-timer.C:
			check()
		}
	}
}
func (a *BOLDAutomation) Refresh(ctx context.Context) (report *BOLDAutoReport, err error) {
	if !a.tick.TryLock() {
		return a.Status(), ErrBOLDAutoBusy
	}
	defer a.tick.Unlock()
	if a.configErr != nil {
		r := a.Status()
		r.Status = "unavailable"
		r.NextCheckAt = a.now().Add(a.interval).Unix()
		r.Reasons = []string{BOLDCampaignFailureReason(a.configErr)}
		a.publish(r)
		return r, a.configErr
	}
	a.running.Store(true)
	defer a.running.Store(false)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	session, err := a.store.AcquireBOLD(ctx)
	if err != nil {
		r := a.Status()
		r.Status = "unavailable"
		r.Running = false
		r.Reasons = []string{BOLDCampaignFailureReason(err)}
		r.NextCheckAt = a.now().Add(a.interval).Unix()
		a.publish(r)
		return r, err
	}
	defer session.Close()
	r, err := session.Load(ctx)
	if err != nil {
		r := a.Status()
		r.Status = "unavailable"
		r.Reasons = []string{BOLDCampaignFailureReason(err)}
		r.NextCheckAt = a.now().Add(a.interval).Unix()
		a.publish(r)
		return r, err
	}
	if r == nil {
		r = &BOLDAutoReport{Results: []BOLDAutoResult{}, Reasons: []string{}}
	}
	r.IntervalSeconds = int64(a.interval / time.Second)
	r.CheckedAt = a.now().Unix()
	r.NextCheckAt = a.now().Add(a.interval).Unix()
	r.Reasons = []string{}
	r.Status = "checking"
	if _, ok := a.store.(*boldMemoryStore); ok {
		r.Storage = "memory"
	} else {
		r.Storage = "postgres"
	}
	a.publish(r)
	defer func() {
		if err != nil {
			r.Status = "retry_pending"
			r.Reasons = append(r.Reasons, BOLDCampaignFailureReason(err))
		}
		if results, e := session.Results(ctx, 20); e == nil {
			r.Results = results
			for _, result := range results {
				if result.Root == r.Root && result.Campaign.Allocation != nil && result.Campaign.Allocation.Publication != nil {
					r.RootPublicationStatus = "verified_for_returned_campaigns"
					break
				}
			}
			if err == nil && r.Status == "up_to_date" {
				for _, result := range results {
					if result.Campaign.End <= r.SnapshotTimestamp && result.Campaign.HistoricalAPR == nil {
						r.Status = "checked_with_pending_campaigns"
						break
					}
				}
			}
		}
		if e := session.Save(ctx, r); e != nil && err == nil {
			err = e
			r.Status = "retry_pending"
			r.Reasons = append(r.Reasons, BOLDCampaignFailureReason(e))
		}
		r.NextCheckAt = a.now().Add(a.interval).Unix()
		a.publish(r)
		select {
		case a.wake <- struct{}{}:
		default:
		}
		report = cloneBOLDAutoReport(r)
	}()
	state, logs, closeReaders, err := a.readers(ctx)
	if err != nil {
		return r, err
	}
	defer closeReaders()
	chain, err := state.ChainID(ctx)
	if err != nil || chain == nil || chain.Cmp(big.NewInt(1)) != 0 {
		return r, boldCampaignFailure("bold_campaign_chain_mismatch_or_unavailable")
	}
	head, err := state.HeaderByNumber(ctx, big.NewInt(-3)) // finalized, never silently latest
	if err != nil || head == nil || head.Number == nil || !head.Number.IsUint64() || head.Number.Sign() <= 0 || head.Time == 0 {
		return r, boldCampaignFailure("bold_finalized_snapshot_unavailable")
	}
	root, err := readBOLDAutoRoot(ctx, state, head.Number.Uint64())
	if err != nil {
		return r, err
	}
	previousSnapshot := BOLDAutoCheckpoint{Block: r.SnapshotBlock, Hash: r.SnapshotHash}
	r.SnapshotTimestamp = head.Time
	r.RootChanged = r.Root != root
	r.Root = root
	r.RootPublicationStatus = "observed_onchain"
	r.SnapshotBlock = head.Number.Uint64()
	r.SnapshotHash = head.Hash()
	slog.Info("StakeDAO BOLD automation", "event", "root_checked", "block", r.SnapshotBlock, "root", r.Root.Hex(), "changed", r.RootChanged)
	if r.Cursor != nil {
		h, e := state.HeaderByNumber(ctx, new(big.Int).SetUint64(r.Cursor.Block))
		if e != nil || h == nil {
			return r, boldCampaignFailure("bold_discovery_checkpoint_unavailable")
		}
		if h.Hash() != r.Cursor.Hash {
			if e := session.ResetDiscovery(ctx); e != nil {
				return r, e
			}
			r.Cursor = nil
			r.Reasons = append(r.Reasons, "bold_discovery_reorg_replaying")
		}
	}
	if previousSnapshot.Block != 0 && (r.Cursor == nil || previousSnapshot.Block != r.Cursor.Block) {
		h, e := state.HeaderByNumber(ctx, new(big.Int).SetUint64(previousSnapshot.Block))
		if e != nil || h == nil {
			return r, boldCampaignFailure("bold_previous_snapshot_unavailable")
		}
		if h.Hash() != previousSnapshot.Hash {
			if e := session.ResetDiscovery(ctx); e != nil {
				return r, e
			}
			r.Cursor = nil
			r.Reasons = append(r.Reasons, "bold_snapshot_reorg_replaying")
		}
	}
	if r.DiscoveryStartBlock == 0 {
		r.DiscoveryStartBlock = 1
		if r.SnapshotBlock > 14999 {
			r.DiscoveryStartBlock = r.SnapshotBlock - 14999
		}
		if text := strings.TrimSpace(os.Getenv("STAKEDAO_BOLD_START_BLOCK")); text != "" {
			n, e := strconv.ParseUint(text, 10, 64)
			if e != nil || n == 0 || n > r.SnapshotBlock {
				return r, boldCampaignFailure("bold_discovery_start_block_invalid")
			}
			r.DiscoveryStartBlock = n
		}
		if e := session.Save(ctx, r); e != nil {
			return r, e
		}
	}
	from := r.DiscoveryStartBlock
	if r.Cursor != nil {
		from = r.Cursor.Block + 1
	}
	if from <= r.SnapshotBlock {
		through := min(r.SnapshotBlock, from+14999)
		discovery, e := NewBOLDCampaignInspector(state, logs, nil).Inspect(ctx, from, through)
		if e != nil {
			return r, e
		}
		checkpoint := RegistryCheckpoint{Block: through, Hash: discovery.BlockHash}
		if e := session.SaveDiscovery(ctx, from, checkpoint, discovery.Campaigns); e != nil {
			return r, e
		}
		r.Cursor = &BOLDAutoCheckpoint{Block: checkpoint.Block, Hash: checkpoint.Hash}
	}
	r.CaughtUp = r.Cursor != nil && r.Cursor.Block == r.SnapshotBlock
	pending, err := session.Pending(ctx, head.Time, a.now().Unix(), r.Root, 2)
	if err != nil {
		return r, err
	}
	source := a.source()
	for _, item := range pending {
		if item.Failures < 0 || item.Failures > 32 {
			item.Failures = 0
		}
		if item.AttemptRoot != r.Root {
			item.Failures = 0
		}
		item.AttemptRoot = r.Root
		item.AttemptedAt = a.now().Unix()
		c := item.Campaign
		raw, e := session.Publication(ctx, c.ID)
		if e != nil {
			return r, e
		}
		var bundle *boldAutomaticAllocation
		if len(raw) > 0 {
			bundle = &boldAutomaticAllocation{}
			if json.Unmarshal(raw, bundle) != nil || validateBOLDAutomaticAllocation(bundle, c) != nil {
				return r, boldCampaignFailure("cached_publication_invalid")
			}
		} else {
			bundle, e = source.prepare(ctx, c, r.SnapshotBlock)
		}
		if e == nil && bundle.Snapshot <= r.SnapshotBlock {
			inspector := NewBOLDCampaignInspector(state, logs, nil)
			inspector.creationThrough = c.CreationBlock
			inspector.selectedID = &c.ID
			inspector.allocationProvider = func(ctx context.Context, run *boldResearchRun, r BOLDCampaignReport, c BOLDCampaignRecord) (BOLDAllocationEvidence, error) {
				evidence, err := bundle.provider(ctx, run, r, c)
				if err == nil {
					encoded, _ := json.Marshal(bundle)
					if e := session.SavePublication(ctx, c.ID, encoded); e != nil {
						return evidence, e
					}
				}
				return evidence, err
			}
			var result *BOLDCampaignReport
			result, e = inspector.Inspect(ctx, c.CreationBlock, bundle.Snapshot)
			if e == nil {
				found := false
				for _, record := range result.Campaigns {
					if record.ID == c.ID {
						item.Campaign = record
						found = true
						break
					}
				}
				if !found {
					e = boldCampaignFailure("bold_discovered_campaign_missing")
				}
				item.SnapshotBlock = result.BlockNumber
				item.SnapshotHash = result.BlockHash
				item.Root = result.Root
				item.RPCRequests = result.RPCRequests
			}
		} else if e == nil {
			e = boldCampaignFailure("publication_snapshot_not_finalized")
		}
		if e != nil {
			item.Campaign.Reasons = []string{BOLDCampaignFailureReason(e)}
		}
		if item.Campaign.HistoricalAPR == nil {
			item.Failures++
			delay := time.Hour * time.Duration(1<<min(item.Failures-1, 5))
			if delay > 24*time.Hour {
				delay = 24 * time.Hour
			}
			item.RetryAfter = a.now().Add(delay).Unix()
		} else {
			item.Failures = 0
			item.RetryAfter = 0
		}
		if e := session.SaveResult(ctx, item); e != nil {
			return r, e
		}
	}
	checked, err := state.HeaderByNumber(ctx, head.Number)
	if err != nil || checked == nil {
		return r, boldCampaignFailure("bold_automation_snapshot_unavailable")
	}
	if checked.Hash() != head.Hash() {
		if e := session.ResetDiscovery(ctx); e != nil {
			return r, e
		}
		r.Cursor = nil
		r.HasPending = false
		r.RootPublicationStatus = "snapshot_reorganized"
		return r, boldCampaignFailure("bold_automation_snapshot_reorganized")
	}
	remaining, e := session.Pending(ctx, head.Time, 9223372036854775807, r.Root, 1)
	if e != nil {
		return r, e
	}
	r.HasPending = len(remaining) > 0
	r.Status = "up_to_date"
	if r.HasPending {
		r.Status = "checked_with_pending_campaigns"
	}
	if !r.CaughtUp {
		r.Status = "catching_up"
	}
	return r, nil
}
func readBOLDAutoRoot(ctx context.Context, state BOLDCampaignStateReader, block uint64) (common.Hash, error) {
	a, _ := abi.JSON(strings.NewReader(boldCampaignResearchABI))
	data, _ := a.Pack("root")
	out, err := state.CallContract(ctx, ethereum.CallMsg{To: &boldCampaignDistributor, Data: data}, new(big.Int).SetUint64(block))
	if err != nil {
		return common.Hash{}, boldCampaignFailure("bold_root_read_unavailable")
	}
	values, err := a.Unpack("root", out)
	if err != nil || len(values) != 1 {
		return common.Hash{}, boldCampaignFailure("bold_root_read_invalid")
	}
	root, ok := values[0].([32]byte)
	if !ok || root == ([32]byte{}) {
		return common.Hash{}, boldCampaignFailure("bold_root_read_invalid")
	}
	return common.Hash(root), nil
}

// Memory mode preserves functionality without DATABASE_URL; it explicitly
// reports its non-durable storage rather than claiming a persisted cursor.
type boldMemoryStore struct {
	resultsMu    sync.RWMutex
	lease        sync.Mutex
	report       *BOLDAutoReport
	results      map[uint64]BOLDAutoResult
	publications map[uint64][]byte
}
type boldMemorySession struct{ store *boldMemoryStore }

func newBOLDMemoryStore() *boldMemoryStore {
	return &boldMemoryStore{results: map[uint64]BOLDAutoResult{}, publications: map[uint64][]byte{}}
}
func (s *boldMemoryStore) AcquireBOLD(ctx context.Context) (BOLDAutoSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !s.lease.TryLock() {
		return nil, ErrBOLDAutoBusy
	}
	return &boldMemorySession{s}, nil
}
func (s *boldMemorySession) Close() error { s.store.lease.Unlock(); return nil }
func (s *boldMemorySession) Load(context.Context) (*BOLDAutoReport, error) {
	if s.store.report == nil {
		return nil, nil
	}
	return cloneBOLDAutoReport(s.store.report), nil
}
func (s *boldMemorySession) Save(_ context.Context, r *BOLDAutoReport) error {
	s.store.report = cloneBOLDAutoReport(r)
	return nil
}
func (s *boldMemorySession) SaveDiscovery(_ context.Context, from uint64, to RegistryCheckpoint, records []BOLDCampaignRecord) error {
	s.store.resultsMu.Lock()
	defer s.store.resultsMu.Unlock()
	r := s.store.report
	if r == nil {
		return ErrBOLDAutoStorage
	}
	expected := r.DiscoveryStartBlock
	if r.Cursor != nil {
		expected = r.Cursor.Block + 1
	}
	if from != expected || to.Block < from || to.Hash == (common.Hash{}) {
		return boldCampaignFailure("bold_discovery_cursor_conflict")
	}
	for _, c := range records {
		if _, ok := s.store.results[c.ID]; !ok {
			s.store.results[c.ID] = BOLDAutoResult{Campaign: c}
		}
	}
	r.Cursor = &BOLDAutoCheckpoint{Block: to.Block, Hash: to.Hash}
	return nil
}
func (s *boldMemorySession) ResetDiscovery(context.Context) error {
	s.store.resultsMu.Lock()
	defer s.store.resultsMu.Unlock()
	s.store.report.Cursor = nil
	s.store.results = map[uint64]BOLDAutoResult{}
	s.store.publications = map[uint64][]byte{}
	return nil
}
func (s *boldMemorySession) Pending(_ context.Context, timestamp uint64, now int64, root common.Hash, limit int) ([]BOLDAutoResult, error) {
	s.store.resultsMu.RLock()
	defer s.store.resultsMu.RUnlock()
	out := []BOLDAutoResult{}
	for _, r := range s.store.results {
		if r.Campaign.End <= timestamp && r.Campaign.HistoricalAPR == nil && (r.RetryAfter <= now || r.AttemptRoot != root) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AttemptedAt != out[j].AttemptedAt {
			return out[i].AttemptedAt < out[j].AttemptedAt
		}
		return out[i].Campaign.ID > out[j].Campaign.ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (s *boldMemorySession) Results(_ context.Context, limit int) ([]BOLDAutoResult, error) {
	s.store.resultsMu.RLock()
	defer s.store.resultsMu.RUnlock()
	out := []BOLDAutoResult{}
	for _, r := range s.store.results {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Campaign.ID > out[j].Campaign.ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (s *boldMemorySession) SaveResult(_ context.Context, r BOLDAutoResult) error {
	s.store.resultsMu.Lock()
	defer s.store.resultsMu.Unlock()
	s.store.results[r.Campaign.ID] = r
	return nil
}
func (s *boldMemorySession) Publication(_ context.Context, id uint64) ([]byte, error) {
	return append([]byte(nil), s.store.publications[id]...), nil
}
func (s *boldMemorySession) SavePublication(_ context.Context, id uint64, raw []byte) error {
	s.store.publications[id] = append([]byte(nil), raw...)
	return nil
}
