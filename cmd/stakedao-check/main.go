// stakedao-check runs a bounded manual mainnet check; normal go test never runs it.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"ABIevm/internal/service/prices"
	"ABIevm/internal/service/stakedao"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// Manual sample candidates from gaugesMainFromController in the user's original
// stakeDaoService.go (commit ec418eb). Every registration is read onchain; this
// list is only for the diagnostic command, never production pool discovery.
const sampleGauges = "0xbE6228125448E40F5DCBB2DbdF7fF3F5721000B4," + // evaUSDC/evaUSDT
	"0x3285987Bbd0b695Ac48DC8571F519065B50aBA07," + // avUSD/evaUSDC: missing USD anchor is a useful negative case
	"0x326b6d1a26Fd04afAa349340022076b5a2eb0c7C," + // frxUSD/scrvUSD
	"0xa5F5DBdFc6baFc69bb4107AF97Ca79519304Dbd7," + // srRoyUSDC/frxUSD
	"0x8F4e42343AF1CBF4f364cE448252d801E3f73937" // frxUSD/evaUSDT

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		// Transport errors can include a provider URL with its access token.
		message := err.Error()
		if endpoint := os.Getenv("STAKEDAO_ETHEREUM_RPC_URL"); endpoint != "" {
			message = strings.ReplaceAll(message, endpoint, "[RPC endpoint]")
		}
		message = regexp.MustCompile(`https?://[^\s"<>]+`).ReplaceAllString(message, "[URL hidden]")
		fmt.Fprintln(os.Stderr, "StakeDAO check failed:", message)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, output, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("stakedao-check", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	limit := flags.Int("limit", 1, "maximum pools to check (1–5)")
	gaugeList := flags.String("gauges", sampleGauges, "1–5 gauge addresses, comma-separated; checked against current Controller state")
	from := flags.Uint64("from", 0, "first registration block (requires -to), or first campaign creation block with -bold-campaigns")
	to := flags.Uint64("to", 0, "optional last registration block; requires -from; at most 100 blocks")
	filename := flags.String("output", "", "save JSON to this file only after a successful check")
	withDiagnostics := flags.Bool("diagnostics", false, "check the standard 2/5 pools or explicit -gauges with price provenance and PoolUtilities comparison")
	blockNumber := flags.Uint64("block", 0, "diagnostics snapshot block (implies strict prices), or required final block with -bold-campaigns")
	strictPrices := flags.Bool("strict-prices", false, "diagnostics only: read all prices at the snapshot block in an isolated cache")
	weethFeeDays := flags.Int("weeth-fee-days", 0, "optional weETH swap-fee estimates: snapshot APR and sampled historical APR/APY; explicit weETH gauge only, 1, 7 or 30 days")
	boldCampaigns := flags.Bool("bold-campaigns", false, "isolated BOLD publication and historical price/capital check; requires -from and -block; no server or database")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *boldCampaigns {
		invalid := flags.NArg() != 0
		flags.Visit(func(f *flag.Flag) {
			if f.Name != "bold-campaigns" && f.Name != "from" && f.Name != "block" && f.Name != "output" {
				invalid = true
			}
		})
		if invalid || *from == 0 || *blockNumber < *from || *blockNumber-*from >= 240000 {
			return fmt.Errorf("use -bold-campaigns -from FIRST -block LAST [-output FILE]; positive inclusive range, at most 240000 blocks; no other flags")
		}
		return runBOLDCampaigns(ctx, *from, *blockNumber, *filename, output, diagnostics)
	}
	if *weethFeeDays != 0 && !*withDiagnostics {
		return fmt.Errorf("-weeth-fee-days requires -diagnostics and the explicit weETH gauge")
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	if strings.TrimSpace(os.Getenv("STAKEDAO_ETHEREUM_RPC_URL")) == "" {
		return fmt.Errorf("set STAKEDAO_ETHEREUM_RPC_URL in this terminal before running the check")
	}
	if *limit < 1 || *limit > stakedao.MaxSamplePools {
		return fmt.Errorf("use -limit 1..5")
	}
	windowFlags, explicitGauges, blockFlag, strictFlag := 0, false, false, false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "from" || f.Name == "to" {
			windowFlags++
		}
		if f.Name == "gauges" {
			explicitGauges = true
		}
		if f.Name == "block" {
			blockFlag = true
		}
		if f.Name == "strict-prices" {
			strictFlag = true
		}
	})
	if (blockFlag || strictFlag) && !*withDiagnostics || blockFlag && *blockNumber == 0 {
		return fmt.Errorf("-block must be positive and -block/-strict-prices require -diagnostics")
	}
	if *withDiagnostics && (windowFlags != 0 || (!explicitGauges && *limit != 2 && *limit != 5)) {
		return fmt.Errorf("use -diagnostics -limit 2 or 5, or explicit -gauges with -limit 1..5; no -from/-to")
	}
	if windowFlags > 0 && (windowFlags != 2 || explicitGauges || *from > *to || *to-*from >= 100) {
		return fmt.Errorf("use both -from and -to for a window of at most 100 blocks, or use -gauges")
	}
	var gauges []common.Address
	if windowFlags == 0 && (!*withDiagnostics || explicitGauges) {
		seen := make(map[common.Address]bool)
		for _, text := range strings.Split(*gaugeList, ",") {
			text = strings.TrimSpace(text)
			if !common.IsHexAddress(text) {
				return fmt.Errorf("each gauge must be a valid Ethereum address")
			}
			gauge := common.HexToAddress(text)
			if gauge == (common.Address{}) || seen[gauge] {
				return fmt.Errorf("gauge addresses must be nonzero and unique")
			}
			seen[gauge] = true
			gauges = append(gauges, gauge)
		}
		if len(gauges) > stakedao.MaxSamplePools {
			return fmt.Errorf("select at most five gauges")
		}
		if len(gauges) > *limit {
			gauges = gauges[:*limit]
		}
	}
	priceStore := prices.NewMemoryStore()
	service := stakedao.NewStakeDAOService(prices.NewTokenPriceService(priceStore, prices.NewContractSource(priceStore)))
	var result *dto.StakeDAOPoolsResponse
	var err error
	fmt.Fprintln(diagnostics, "At most 5 RPC requests/sec and 300 attempts; CU cost depends on the provider.")
	if *withDiagnostics {
		fmt.Fprintf(diagnostics, "Checking %d reference pools with APR components, cached quote provenance and Convex control rates.\n", *limit)
		options := stakedao.DiagnosticOptions{BlockNumber: *blockNumber, StrictPrices: *strictPrices, WeETHFeeDays: *weethFeeDays}
		if explicitGauges {
			result, err = service.GetGaugeDiagnosticsAt(ctx, "ethereum", gauges, options)
		} else {
			result, err = service.GetPoolDiagnosticsAt(ctx, "ethereum", *limit, options)
		}
	} else if windowFlags == 0 {
		fmt.Fprintf(diagnostics, "Checking %d explicit gauge(s) using current Controller state; no log scan or historical eth_getCode.\n", len(gauges))
		result, err = service.GetPoolsForGauges(ctx, "ethereum", gauges, *limit)
	} else {
		fmt.Fprintf(diagnostics, "Checking up to %d pools from registration blocks %d–%d.\n", *limit, *from, *to)
		result, err = service.GetPoolsSample(ctx, "ethereum", *from, *to, *limit)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(diagnostics, "Loaded %d pool(s) at block %d; %d diagnostic issue(s).\n", len(result.Pools), result.BlockNumber, len(result.Errors))
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(result); err != nil {
		return err
	}
	if *filename == "" {
		_, err := output.Write(buffer.Bytes())
		return err
	}
	return saveResult(*filename, buffer.Bytes(), diagnostics)
}

// This is a manual entry point to the isolated module, not a service integration.
// Only the registered reviewed root enables allocation/valuation; other roots
// remain unknown. Results never change the main pool APR/APY response.
func runBOLDCampaigns(ctx context.Context, from, block uint64, filename string, output, diagnostics io.Writer) error {
	stateURL := strings.TrimSpace(os.Getenv("STAKEDAO_ETHEREUM_RPC_URL"))
	logsURL := strings.TrimSpace(os.Getenv("STAKEDAO_ETHEREUM_LOGS_RPC_URL"))
	if stateURL == "" {
		return fmt.Errorf("set STAKEDAO_ETHEREUM_RPC_URL in this terminal or this IDE Run Configuration")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	state, err := ethclient.DialContext(ctx, stateURL)
	if err != nil {
		return fmt.Errorf("BOLD state RPC connection failed; check STAKEDAO_ETHEREUM_RPC_URL")
	}
	defer state.Close()
	logs := state
	if logsURL != "" && logsURL != stateURL {
		logs, err = ethclient.DialContext(ctx, logsURL)
		if err != nil {
			return fmt.Errorf("BOLD logs RPC connection failed; check STAKEDAO_ETHEREUM_LOGS_RPC_URL")
		}
		defer logs.Close()
		fmt.Fprintln(diagnostics, "Using the configured logs RPC for events; the primary RPC reads contract state.")
	} else {
		fmt.Fprintln(diagnostics, "Using the primary RPC for state and events; no separate logs endpoint configured.")
	}
	fmt.Fprintf(diagnostics, "BOLD/USDC: creation blocks %d–%d; at most 5 RPC/sec, 300 calls, 2 minutes.\n", from, block)
	report, err := stakedao.NewBOLDPublishedCampaignInspector(state, logs).Inspect(ctx, from, block)
	if err != nil {
		return err
	}
	fmt.Fprintf(diagnostics, "Checked %d campaign(s); %d RPC calls; status=%s. Historical estimates remain separate from current APR.\n", len(report.Campaigns), report.RPCRequests, report.Status)
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		return err
	}
	if filename != "" {
		return saveResult(filename, buffer.Bytes(), diagnostics)
	}
	_, err = output.Write(buffer.Bytes())
	return err
}

func saveResult(filename string, data []byte, diagnostics io.Writer) error {
	path, err := filepath.Abs(filename)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".stakedao-check-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	fmt.Fprintln(diagnostics, "JSON saved:", path)
	return nil
}
