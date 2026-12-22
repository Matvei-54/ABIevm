package internal

import (
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestStakeDAOCalculationSwaggerAndTwoManualRequests(t *testing.T) {
	now := uint64(time.Now().Unix())
	var discoveries atomic.Int64
	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch request.Method {
		case "eth_chainId":
			result = "0x1"
		case "eth_blockNumber":
			result = "0xa"
		case "eth_getBlockByNumber":
			result = &types.Header{Number: big.NewInt(10), Time: now, Difficulty: big.NewInt(0), Extra: []byte{}}
		case "eth_getLogs":
			discoveries.Add(1)
			result = []types.Log{}
		default:
			t.Errorf("unexpected RPC in empty-registry manual test: %s", request.Method)
			w.WriteHeader(500)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer rpcServer.Close()
	t.Setenv("STAKEDAO_ETHEREUM_RPC_URL", rpcServer.URL)
	t.Setenv("STAKEDAO_CONTROLLER_DEPLOYMENT_BLOCK", "3")
	server := NewServer()
	prepare := httptest.NewRecorder()
	server.e.ServeHTTP(prepare, httptest.NewRequest(http.MethodPost, "/reservesStakedao/ethereum/calculations/prepare?strictPrices=true", nil))
	var first dto.StakeDAOCalculationResponse
	if prepare.Code != http.StatusOK || json.Unmarshal(prepare.Body.Bytes(), &first) != nil || len(first.CalculationID) != 32 || first.Status != "ready_for_prices" || !first.StrictPrices || first.BlockHash == nil {
		t.Fatalf("prepare route failed: %d %s", prepare.Code, prepare.Body.String())
	}
	before := discoveries.Load()
	for range 2 {
		second := httptest.NewRecorder()
		server.e.ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/reservesStakedao/ethereum/calculations/"+first.CalculationID+"/prices?maxPrices=3", nil))
		var result dto.StakeDAOCalculationResponse
		if second.Code != http.StatusOK || json.Unmarshal(second.Body.Bytes(), &result) != nil || result.Status != "complete" || result.CalculationID != first.CalculationID || result.BlockNumber != first.BlockNumber || result.Progress.PendingPrices != 0 {
			t.Fatalf("continuation route failed: %d %s", second.Code, second.Body.String())
		}
	}
	if discoveries.Load() != before {
		t.Fatal("price request repeated registry discovery")
	}
	specData, err := json.Marshal(swaggerSpecForCalculations(t, server))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]struct {
			Post *struct {
				ID string `json:"operationId"`
			} `json:"post"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(specData, &spec); err != nil {
		t.Fatal(err)
	}
	for path, id := range map[string]string{
		"/reservesStakedao/{network}/calculations/prepare":                "prepareStakeDAOCalculation",
		"/reservesStakedao/{network}/calculations/{calculationId}/prices": "calculateStakeDAOPrepared",
	} {
		operation := spec.Paths[path].Post
		if operation == nil || operation.ID != id {
			t.Fatal("new method missing from generated Swagger", path)
		}
	}
}

func swaggerSpecForCalculations(t *testing.T, server *Server) map[string]any {
	t.Helper()
	r := httptest.NewRecorder()
	server.e.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/swagger/doc.json", nil))
	var spec map[string]any
	if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &spec) != nil {
		t.Fatalf("Swagger unavailable: %d %s", r.Code, r.Body.String())
	}
	return spec
}

func TestStakeDAOCalculationHTTPValidation(t *testing.T) {
	t.Setenv("STAKEDAO_ETHEREUM_RPC_URL", "http://must-not-connect.invalid")
	server := NewServer()
	for _, query := range []string{"gauges=", "gauges=bad", "block=0", "block=oops", "strictPrices=oops"} {
		r := httptest.NewRecorder()
		server.e.ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/reservesStakedao/ethereum/calculations/prepare?"+query, nil))
		if r.Code != http.StatusBadRequest {
			t.Fatalf("bad query accepted %s: %d", query, r.Code)
		}
	}
	for _, query := range []string{"maxPrices=0", "maxPrices=33", "maxPrices=oops", "maxPrices="} {
		r := httptest.NewRecorder()
		server.e.ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/reservesStakedao/ethereum/calculations/missing/prices?"+query, nil))
		if r.Code != http.StatusBadRequest {
			t.Fatalf("bad limit accepted %s: %d", query, r.Code)
		}
	}
	for path, status := range map[string]int{
		"/reservesStakedao/ethereum/calculations/missing/prices": http.StatusNotFound,
		"/reservesStakedao/base/calculations/prepare":            http.StatusBadRequest,
	} {
		r := httptest.NewRecorder()
		server.e.ServeHTTP(r, httptest.NewRequest(http.MethodPost, path, nil))
		if r.Code != status {
			t.Fatalf("invalid calculation request %s: %d %s", path, r.Code, r.Body.String())
		}
	}
}
