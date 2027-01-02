package stakedao

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"ABIevm/internal/service/prices"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"
)

const stakeDAOCoinGeckoSource = "coingecko_current"

// Address lookup only: never search by ticker or infer a peg. One address per
// request also works on plans that limit simple/token_price to one contract.
type stakeDAOCoinGecko struct {
	client                  *http.Client
	baseURL, header, apiKey string
}

func newStakeDAOCoinGecko(client *http.Client) *stakeDAOCoinGecko {
	if client == nil {
		client = &http.Client{Timeout: stakeDAOAPITimeout}
	}
	s := &stakeDAOCoinGecko{client: client, baseURL: "https://api.coingecko.com/api/v3"}
	if key := strings.TrimSpace(os.Getenv("STAKEDAO_COINGECKO_PRO_API_KEY")); key != "" {
		s.baseURL, s.header, s.apiKey = "https://pro-api.coingecko.com/api/v3", "x-cg-pro-api-key", key
	} else if key := strings.TrimSpace(os.Getenv("STAKEDAO_COINGECKO_DEMO_API_KEY")); key != "" {
		s.header, s.apiKey = "x-cg-demo-api-key", key
	}
	return s
}

type stakeDAOAPIHTTPError struct{ status int }

func (e stakeDAOAPIHTTPError) Error() string { return "price API HTTP error" }

func (s *stakeDAOCoinGecko) Fetch(ctx context.Context, chainID int64, tokens []common.Address) (map[common.Address]prices.Quote, error) {
	if chainID != 1 {
		return nil, errors.New("CoinGecko StakeDAO source supports Ethereum only")
	}
	quotes := make(map[common.Address]prices.Quote)
	seen := make(map[common.Address]bool)
	for _, token := range tokens {
		if seen[token] || !stakeDAOAPIAddress(token) {
			continue
		}
		seen[token] = true
		address := strings.ToLower(token.Hex())
		query := url.Values{"contract_addresses": {address}, "vs_currencies": {"usd"}, "include_last_updated_at": {"true"}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/simple/token_price/ethereum?"+query.Encode(), nil)
		if err != nil {
			return quotes, err
		}
		if s.header != "" {
			req.Header.Set(s.header, s.apiKey)
		}
		req.Header.Set("Accept", "application/json")
		response, err := s.client.Do(req)
		if err != nil {
			return quotes, err
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return quotes, stakeDAOAPIHTTPError{response.StatusCode}
		}
		var body map[string]struct {
			USD       decimal.Decimal `json:"usd"`
			UpdatedAt int64           `json:"last_updated_at"`
		}
		err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&body)
		response.Body.Close()
		if err != nil {
			return quotes, errors.New("invalid CoinGecko price response")
		}
		if coin, found := body[address]; found {
			var updated time.Time
			if coin.UpdatedAt > 0 {
				updated = time.Unix(coin.UpdatedAt, 0).UTC()
			}
			quotes[token] = prices.Quote{USD: coin.USD, UpdatedAt: updated, Source: stakeDAOCoinGeckoSource}
		}
	}
	return quotes, nil
}
