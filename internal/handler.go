package internal

import (
	_ "ABIevm/docs"
	"ABIevm/internal/service/prices"
	"ABIevm/internal/service/stakedao"
	dto "ABIevm/internal/service/stakedao/dto"

	//"ABIevm/internal/dto"
	"ABIevm/internal/service"
	"context"
	"errors"
	//"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"strconv"
	"strings"

	//decoder "ABIevm/internal/util"

	//"github.com/ethereum/go-ethereum/accounts/abi"

	//"github.com/ethereum/go-ethereum"
	//"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/labstack/echo/v4"
)

type Handler struct {
	evmService     *PlatformService
	abiLoadFetcher *AbiLoadFetcher
	curveService   *internal.CurveService
	stakeDao       *stakedao.StakeDAOService
	boldAutomation *stakedao.BOLDAutomation
	boldCampaigns  func(context.Context, string, uint64, uint64) (*stakedao.BOLDCampaignReport, error)
}

func NewHandler() *Handler { return NewHandlerWithRegistry(nil) }

func NewHandlerWithRegistry(store stakedao.RegistryStore) *Handler {
	priceStore := prices.NewMemoryStore()
	tokenPrices := prices.NewTokenPriceService(priceStore, prices.NewContractSource(priceStore))
	var boldStore stakedao.BOLDAutoStore
	if available, ok := store.(stakedao.BOLDAutoStore); ok {
		boldStore = available
	}
	boldAutomation := stakedao.NewBOLDAutomation(boldStore)
	return &Handler{
		evmService:     NewPlatformService(),
		abiLoadFetcher: NewAbiLoadFetcher(),
		curveService:   internal.NewCurveService(),
		stakeDao:       stakedao.NewStakeDAOServiceWithRegistry(tokenPrices, store).WithBOLDYieldReader(boldAutomation),
		boldCampaigns:  stakedao.InspectBOLDCampaigns,
		boldAutomation: boldAutomation,
	}
}

//type evmClientAdapter struct {
//	evm *evm.EVMClient
//}
//
//func (a *evmClientAdapter) Call(to common.Address, data []byte) ([]byte, error) {
//	return a.evm.CallContract(to, data)
//}

// @Summary      Получить данные всех резервов Aave V3
// @Description  Возвращает полный список резервов с параметрами (LTV, ликвидность, цены и т.д.)
// @Tags         Aave V3
// @Accept       json
// @Produce      json
// @Param        network  path      string  true  "Название сети: ethereum | arbitrum | polygon | optimism | base"
// @Success      200      {object}  interface{}
// @Failure      400      {object}  map[string]string
// @Failure      500      {object}  map[string]string
// @Router       /reservesAave/{network} [get]
func (h *Handler) HandleGetAaveReserves(c echo.Context) error {
	provider := c.Param("network")

	if provider == "" {
		log.Println("provider is empty")
	}

	network := Networks[provider]

	// build calldata and call

	raw, err := h.evmService.CallContract(common.HexToAddress(network.contractUIProvider), network.rpcUrl)
	if err != nil {
		log.Println(" - evm call CallContract ", err.Error())
	}

	fmt.Println(" - after evmService.CallContract")

	//poolsSlice := make([]dto.Pool, 0, 100)

	//fmt.Println(" - stepen const: ", new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	//fmt.Println(" - after Unpack GetReservesData")

	return c.JSON(http.StatusOK, raw)
}

// @Summary      Получить данные всех резервов Curve V3
// @Description  Возвращает полный список резервов с параметрами (LTV, ликвидность, цены и т.д.)
// @Tags         Curve V3
// @Accept       json
// @Produce      json
// @Param        network  path      string  true  "Название сети: ethereum | arbitrum | polygon | optimism | base"
// @Success      200      {object}  interface{}
// @Failure      400      {object}  map[string]string
// @Failure      500      {object}  map[string]string
// @Router       /reservesCurve/{network} [get]
func (h *Handler) HandleGetCurveReserves(c echo.Context) error {
	paramNetwork := c.Param("network")

	if paramNetwork == "" {
		log.Println("provider is empty")
	}
	fmt.Println(" - from HandleGetCurveReserves, before PullCurvePools ")

	h.curveService.PullCurvePools()

	//addressProviderCurve := "0x5ffe7FB82894076ECB99A30D6A32e969e6e35E98"

	//StableSwapRegistry := "0xF98B45FA17DE75FB1aD0e7aFD971b0ca00e379fC"
	//Factory := "0x8F942C20D02bEfc377D41445793068908E2250D0"
	//metaRegistry := "0xF98B45FA17DE75FB1aD0e7aFD971b0ca00e379fC"

	//blockchainClient, err := ethclient.Dial(network.rpcUrl)
	//
	//provider, err := curve.NewUipool(common.HexToAddress(metaRegistry), blockchainClient)
	//if err != nil {
	//	log.Println("Curve NewPool ", err.Error())
	//	return c.JSON(http.StatusInternalServerError, err.Error())
	//}

	//DAI_USDC_USDT := "0xbEbc44782C7dB0a1A60Cb6fe97d0b483032FF1C7"
	//
	//coins, err := provider.GetCoins(&bind.CallOpts{Context: context.Background()}, common.HexToAddress(DAI_USDC_USDT))
	//if err != nil {
	//	log.Println("Curve NewPool ", err.Error())
	//	return err
	//}
	//
	//decimals, err := provider.GetDecimals(&bind.CallOpts{Context: context.Background()}, common.HexToAddress(DAI_USDC_USDT))
	//if err != nil {
	//	log.Println("Curve NewPool ", err.Error())
	//	return err
	//}
	//
	//balances, err := provider.GetBalances(&bind.CallOpts{Context: context.Background()}, common.HexToAddress(DAI_USDC_USDT))
	//if err != nil {
	//	log.Println("Curve NewPool ", err.Error())
	//	return err
	//}
	//if len(coins) != len(decimals) || len(coins) != len(balances) {
	//	log.Println("Curve NewPool ", err.Error())
	//	return errors.New("curve registry invariant violated")
	//}

	//pools := make([]dto.CurveCoin, len(coins))

	//for i := 0; i < len(coins); i++ {
	//	if coins[i] == (common.Address{}) {
	//		continue
	//	}
	//
	//	balanceF := normalized(balances[i], decimals[i])
	//
	//	pools = append(pools, dto.CurveCoin{
	//		Address:  coins[i],
	//		Decimals: decimals[i],
	//		Balance:  balances[i],
	//		BalanceF: balanceF,
	//	})
	//
	//}

	//msg := ethereum.CallMsg{
	//	To:   &to,
	//	Data: data,
	//}

	//result, err := blockchainClient.CallContract(context.Background(), msg, nil)

	//raw, err := h.evmService.CallContract(common.HexToAddress(addressProviderCurve), network.rpcUrl)
	//if err != nil {
	//	log.Println(" - evm call CallContract ", err.Error())
	//}

	fmt.Println(" - after Curve CallContract")

	return c.JSON(http.StatusOK, nil)
}

// @Summary      Получить пулы StakeDAO из блокчейна
// @Description  По умолчанию: name, apr, symbol, address (vault), apy, status (полнота APR). APR относится к vault_rewards: CRV и активным выплатам RewardVault. APY — торговая доходность за 30 дней для проверенных fixed-rate Curve-пулов, требуется историческое состояние RPC. details=true добавляет state и yieldBreakdown с окнами 7/30 дней, источниками, блоками и причинами недоступности. BOLD/USDC boldHistorical читает сохранённый исторический APR. weETH/WETH trading.estimate читает последнюю историческую оценку из памяти, сформированную явным weethFeeDays; повторного сканирования нет, период и блок показаны, текущая apy остаётся null. В apr пула включены crv и vaultExtra; исторические оценки, gauge-проекция и торговая APY показаны отдельно. Поиск цен ограничен отдельным бюджетом: priceResolution показывает покрытие и причину частичного ответа; priceResolution.tokens содержит маршрут, результат, метод/контракт ошибки и отличает незапущенный поиск от прерванного; недоступные цены/APR остаются null. Ограничение этапа цен не отменяет проверку snapshot. poolReads показывает длительность чтений пулов, число и заполнение Multicall-пакетов, максимум одновременных пакетов.
// @Tags         StakeDao
// @Accept       json
// @Produce      json
// @Param        network  path      string  true  "Поддерживаемая сеть: ethereum"
// @Param        details  query     boolean false "Полный ответ с контрактами, TVL и диагностикой" default(false)
// @Success      200      {object}  dto.StakeDAOPoolsSummaryResponse
// @Failure      400      {object}  map[string]string
// @Failure      502      {object}  map[string]string
// @Failure      503      {object}  map[string]string
// @Failure      504      {object}  map[string]string
// @Router       /reservesStakedao/{network} [get]
func (h *Handler) HandleGetStakeDaoReserves(c echo.Context) error {
	details := false
	if value := c.QueryParam("details"); value != "" {
		var err error
		details, err = strconv.ParseBool(value)
		if err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "details must be true or false"})
		}
	}
	result, err := h.stakeDao.GetPools(c.Request().Context(), c.Param("network"))
	if err != nil {
		return stakeDAOHTTPError(c, err)
	}
	if details {
		return c.JSON(http.StatusOK, result)
	}
	return c.JSON(http.StatusOK, result.Summary())
}

// @Summary      Диагностика выбранных пулов StakeDAO
// @Description  Стандартные 2/5 пулов или произвольные 1–5 gauge, без истории регистраций. Исторический BOLD-компонент читается из готовых результатов отдельно от текущего APR. weethFeeDays включает swaps и LP mint/burn weETH/WETH из Postgres/RPC: snapshot APR и historical с оценочными APR/APY, точным порядком изменения LP supply и сверкой по состояниям (до 17 базовых и 4 дополнительных срезов). historical.liquidity содержит блоки, транзакции и позиции mint/burn, а также состояния до/после двух крупнейших операций. yieldBreakdown.trading.estimate содержит оценку; подтверждённая apy остаётся null. poolReads показывает статистику чтений выбранных пулов. priceResolution.tokens показывает результат маршрута каждой запрошенной цены, включая причину отказа EMA/оракула. 5 RPC/с, 300 попыток.
// @Tags         StakeDao
// @Produce      json
// @Param        network  path      string true "Поддерживаемая сеть: ethereum"
// @Param        limit    query     int false "Количество контрольных пулов" Enums(2,5) default(2)
// @Param        gauges   query     string false "1–5 gauge через запятую; при указании limit не используется"
// @Param        block    query     string false "Десятичный номер блока; включает строгие цены этого блока"
// @Param        strictPrices query bool false "Изолированные цены выбранного блока без общего кэша" default(false)
// @Param        weethFeeDays query int false "1/7/30 дней, только weETH gauge. historical/estimate: оценочные APR/APY по историческим срезам; верхняя apy не заполняется" Enums(1,7,30)
// @Success      200      {object}  dto.StakeDAOPoolsResponse
// @Failure      400      {object}  map[string]string
// @Failure      502      {object}  map[string]string
// @Failure      503      {object}  map[string]string
// @Failure      504      {object}  map[string]string
// @Router       /reservesStakedao/{network}/diagnostics [get]
func (h *Handler) HandleGetStakeDaoDiagnostics(c echo.Context) error {
	limit := 2
	if text := c.QueryParam("limit"); text != "" && !c.QueryParams().Has("gauges") {
		var err error
		limit, err = strconv.Atoi(text)
		if err != nil || (limit != 2 && limit != 5) {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "diagnostics limit must be 2 or 5"})
		}
	}
	options := stakedao.DiagnosticOptions{}
	if c.QueryParams().Has("weethFeeDays") {
		value, err := strconv.Atoi(c.QueryParam("weethFeeDays"))
		if err != nil || (value != 1 && value != 7 && value != 30) || !c.QueryParams().Has("gauges") {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "weethFeeDays requires 1, 7 or 30 and the explicit weETH gauge only"})
		}
		options.WeETHFeeDays = value
	}
	if c.QueryParams().Has("block") {
		value, err := strconv.ParseUint(c.QueryParam("block"), 10, 64)
		if err != nil || value == 0 {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "block must be a positive decimal block number"})
		}
		options.BlockNumber = value
	}
	if c.QueryParams().Has("strictPrices") {
		value, err := strconv.ParseBool(c.QueryParam("strictPrices"))
		if err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "strictPrices must be true or false"})
		}
		options.StrictPrices = value
	}
	var result *dto.StakeDAOPoolsResponse
	var err error
	if c.QueryParams().Has("gauges") {
		gauges, parseErr := parseStakeDAOGauges(c.QueryParam("gauges"))
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": parseErr.Error()})
		}
		if err := stakedao.ValidateWeETHFeeSelection(gauges, options.WeETHFeeDays); err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		result, err = h.stakeDao.GetGaugeDiagnosticsAt(c.Request().Context(), c.Param("network"), gauges, options)
	} else {
		result, err = h.stakeDao.GetPoolDiagnosticsAt(c.Request().Context(), c.Param("network"), limit, options)
	}
	if err != nil {
		return stakeDAOHTTPError(c, err)
	}
	if options.BlockNumber != 0 && result.BlockNumber != options.BlockNumber {
		return c.JSON(http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("requested block %d differs from calculation block %d", options.BlockNumber, result.BlockNumber)})
	}
	return c.JSON(http.StatusOK, result)
}

// @Summary      Проверить кампании дополнительных наград BOLD/USDC
// @ID           getStakeDaoBOLDCampaigns
// @Description  Отдельный запуск boldCampaigns.go: сверка финансирования, подтверждённая публикация для зарегистрированного Merkle root и оценка historicalApr по историческим ценам BOLD/LP и капиталу из Deposit/Withdraw vault. allocation.valuation.assetHistory содержит события, LP-seconds и сверки с totalAssets начала/середины/конца. resumeVault без mint не увеличивает капитал. USD-цены интерполируются между 3 точками: это оценка, не текущий APR и не APY. Не входит в основной расчёт пулов; без Postgres. До 240000 блоков, 5 RPC/с, 300 RPC, 2 минуты. При неизвестном root, недоступной истории или несовпадении балансов причина в campaigns.reasons, historicalApr=null; currentApr всегда null. До 4096 событий и 16 блоков с событиями капитала на запрос.
// @Tags         StakeDao
// @Produce      json
// @Param        network path string true "Поддерживаемая сеть" Enums(ethereum)
// @Param        fromBlock query string true "Первый блок создания кампаний, включительно" default(26450710) example(26450710)
// @Param        block query string true "Конечный блок и snapshot состояния, включительно" default(26456929) example(26456929)
// @Success      200 {object} stakedao.BOLDCampaignReport
// @Failure      400 {object} map[string]string
// @Failure      408 {object} map[string]string
// @Failure      502 {object} map[string]string
// @Failure      503 {object} map[string]string
// @Failure      504 {object} map[string]string
// @Router       /reservesStakedao/{network}/bold-campaigns [get]
func (h *Handler) HandleGetStakeDaoBOLDCampaigns(c echo.Context) error {
	if c.Param("network") != "ethereum" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "BOLD campaigns currently support only ethereum", "reason": "unsupported_network"})
	}
	from, fromErr := strconv.ParseUint(c.QueryParam("fromBlock"), 10, 64)
	block, blockErr := strconv.ParseUint(c.QueryParam("block"), 10, 64)
	if fromErr != nil || blockErr != nil || stakedao.ValidateBOLDCampaignRange(from, block) != nil || len(c.QueryParams()["fromBlock"]) != 1 || len(c.QueryParams()["block"]) != 1 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "fromBlock and block must be positive decimal block numbers; inclusive range must contain at most 240000 blocks", "reason": "bold_campaign_invalid_request"})
	}
	inspect := h.boldCampaigns
	if inspect == nil {
		inspect = stakedao.InspectBOLDCampaigns
	}
	report, err := inspect(c.Request().Context(), c.Param("network"), from, block)
	if err != nil {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, stakedao.ErrUnsupportedNetwork), errors.Is(err, stakedao.ErrBOLDCampaignInvalidRequest):
			status = http.StatusBadRequest
		case errors.Is(err, stakedao.ErrBOLDCampaignRPCConfig):
			status = http.StatusServiceUnavailable
		case errors.Is(err, context.DeadlineExceeded):
			status = http.StatusGatewayTimeout
		case errors.Is(err, context.Canceled):
			status = http.StatusRequestTimeout
		}
		return c.JSON(status, map[string]string{"error": "BOLD/USDC campaign check failed", "reason": stakedao.BOLDCampaignFailureReason(err)})
	}
	if report == nil || !report.ScanComplete || report.BlockNumber != block || report.FromBlock != from {
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "BOLD campaign check returned an incomplete or mismatched snapshot", "reason": "bold_campaign_response_mismatch"})
	}
	return c.JSON(http.StatusOK, report)
}

func parseStakeDAOGauges(text string) ([]common.Address, error) {
	parts := strings.Split(text, ",")
	if len(parts) > stakedao.MaxSamplePools {
		return nil, fmt.Errorf("select at most five gauges")
	}
	seen := map[common.Address]bool{}
	var gauges []common.Address
	for _, text := range parts {
		text = strings.TrimSpace(text)
		if !common.IsHexAddress(text) {
			return nil, fmt.Errorf("gauges must be 1–5 nonzero unique Ethereum addresses")
		}
		gauge := common.HexToAddress(text)
		if gauge == (common.Address{}) || seen[gauge] {
			return nil, fmt.Errorf("gauges must be 1–5 nonzero unique Ethereum addresses")
		}
		seen[gauge] = true
		gauges = append(gauges, gauge)
	}
	return gauges, nil
}

// @Summary      Проверить состояние gauge StakeDAO отдельно от доходности
// @Description  1–5 gauge: регистрация, shutdown, pause, is_killed, активы и вес CRV на одном блоке. Возвращает также shutdown и незарегистрированные gauge. Без цен, APR, истории и Postgres. Не более 5 RPC/с и 300 попыток. Null означает неизвестное или неприменимое значение; ошибки полей — в state.issues.
// @Tags         StakeDao
// @Produce      json
// @Param        network path string true "Поддерживаемая сеть: ethereum"
// @Param        gauges query string true "1–5 gauge через запятую"
// @Param        block query string false "Положительный десятичный номер блока; по умолчанию latest"
// @Success      200 {object} dto.StakeDAOPoolStatesResponse
// @Failure      400 {object} map[string]string
// @Failure      502 {object} map[string]string
// @Failure      503 {object} map[string]string
// @Failure      504 {object} map[string]string
// @Router       /reservesStakedao/{network}/state [get]
func (h *Handler) HandleGetStakeDaoState(c echo.Context) error {
	gauges, err := parseStakeDAOGauges(c.QueryParam("gauges"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	var block uint64
	if c.QueryParams().Has("block") {
		block, err = strconv.ParseUint(c.QueryParam("block"), 10, 64)
		if err != nil || block == 0 {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "block must be a positive decimal block number"})
		}
	}
	r, err := h.stakeDao.GetGaugeStatesAt(c.Request().Context(), c.Param("network"), gauges, block)
	if err != nil {
		return stakeDAOHTTPError(c, err)
	}
	return c.JSON(http.StatusOK, r)
}

func stakeDAOHTTPError(c echo.Context, err error) error {
	if err != nil {
		switch {
		case errors.Is(err, stakedao.ErrInvalidDiagnosticBlock):
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "diagnostic block is beyond the current head"})
		case errors.Is(err, stakedao.ErrUnsupportedNetwork):
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "StakeDAO currently supports only ethereum"})
		case errors.Is(err, context.DeadlineExceeded):
			return c.JSON(http.StatusGatewayTimeout, map[string]string{"error": "StakeDAO RPC request timed out"})
		case errors.Is(err, stakedao.ErrRegistryUnavailable), errors.Is(err, stakedao.ErrRegistryReorg):
			return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "StakeDAO registry is unavailable"})
		default:
			// RPC errors may contain the endpoint's API key; never expose them in HTTP responses.
			return c.JSON(http.StatusBadGateway, map[string]string{"error": "StakeDAO blockchain data could not be loaded"})
		}
	}
	return nil
}

func normalized(balance *big.Int, decimal *big.Int) *big.Float {
	base := new(big.Int).Exp(big.NewInt(10), decimal, nil)
	return new(big.Float).Quo(
		new(big.Float).SetInt(balance),
		new(big.Float).SetInt(base),
	)
}

// @Summary Автоматический поиск завершённых BOLD/USDC кампаний и исторический APR
// @ID getStakeDaoBOLDAutomation
// @Description Фоновая проверка finalized root каждый час (STAKEDAO_BOLD_POLL_INTERVAL=1h..24h). Начальное окно — последние 15000 блоков создания кампаний; далее сохранённый cursor. refresh=true немедленно выполняет ограниченный цикл: до 15000 блоков и двух завершённых кампаний. Распределения StakeDAO проверяются по полным Merkle-деревьям, дельтам BOLD, периодам и историческим onchain root. results содержат собственные snapshot/root и historicalApr, не текущую ставку. USD-цены интерполируются по трём точкам. Существующий Postgres после миграции 000003 хранит очередь, публикации и результаты; без БД storage=memory. Неподдержанные recovery/wrapper/debt-модели и отсутствующие данные возвращают причины и null APR. refresh=false читает последний отчёт без RPC. Максимум 5 минут на цикл.
// @Tags StakeDao
// @Produce json
// @Param network path string true "Поддерживаемая сеть" Enums(ethereum)
// @Param refresh query boolean false "Выполнить проверку сейчас; иначе вернуть последний отчёт" default(false)
// @Success 200 {object} stakedao.BOLDAutoReport
// @Failure 400 {object} map[string]string
// @Failure 503 {object} stakedao.BOLDAutoReport
// @Router /reservesStakedao/{network}/bold-campaigns/auto [get]
func (h *Handler) HandleGetStakeDaoBOLDAutomation(c echo.Context) error {
	if c.Param("network") != "ethereum" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "BOLD automation currently supports only ethereum", "reason": "unsupported_network"})
	}
	refresh := false
	if values, present := c.QueryParams()["refresh"]; present {
		if len(values) != 1 || (values[0] != "true" && values[0] != "false") {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "refresh must be true or false", "reason": "invalid_refresh"})
		}
		refresh = values[0] == "true"
	}
	if h.boldAutomation == nil {
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "BOLD automation unavailable"})
	}
	if !refresh {
		return c.JSON(http.StatusOK, h.boldAutomation.Status())
	}
	report, err := h.boldAutomation.Refresh(c.Request().Context())
	if errors.Is(err, stakedao.ErrBOLDAutoBusy) {
		return c.JSON(http.StatusOK, report)
	}
	if err != nil {
		return c.JSON(http.StatusServiceUnavailable, report)
	}
	return c.JSON(http.StatusOK, report)
}
