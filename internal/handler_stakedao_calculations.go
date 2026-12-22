package internal

import (
	"errors"
	"net/http"
	"strconv"

	"ABIevm/internal/service/stakedao"
	dto "ABIevm/internal/service/stakedao/dto"
	"github.com/labstack/echo/v4"
)

// HandlePrepareStakeDAOCalculation reads contracts without fetching prices.
// @Summary Прочитать данные StakeDAO без расчёта цен (шаг 1)
// @ID prepareStakeDAOCalculation
// @Description Отдельный ручной тест: читает регистрации, балансы и ставки наград, без поиска USD-цен и торговой истории. Возвращает calculationId для шага 2. Снимок хранится только в памяти 15 минут; после перезапуска повторите шаг 1. Не создаёт фоновых заданий и не требует новых миграций. Без gauges читает весь реестр. Для проверки трёх контрольных пулов передайте их gauge через запятую. Явный block автоматически включает строгие цены.
// @Tags StakeDao
// @Produce json
// @Param network path string true "Сеть" Enums(ethereum)
// @Param gauges query string false "1–5 gauge; без параметра весь реестр"
// @Param block query string false "Необязательный десятичный блок; по умолчанию определяется автоматически"
// @Param strictPrices query boolean false "Только ончейн-цены сохранённого блока, без текущего API" default(false)
// @Success 200 {object} dto.StakeDAOCalculationResponse
// @Failure 400 {object} map[string]string
// @Failure 502 {object} map[string]string
// @Failure 503 {object} map[string]string
// @Failure 504 {object} map[string]string
// @Router /reservesStakedao/{network}/calculations/prepare [post]
func (h *Handler) HandlePrepareStakeDAOCalculation(c echo.Context) error {
	options := stakedao.CalculationOptions{}
	var err error
	if c.QueryParams().Has("gauges") {
		options.Gauges, err = parseStakeDAOGauges(c.QueryParam("gauges"))
		if err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
	}
	if c.QueryParams().Has("block") {
		options.BlockNumber, err = strconv.ParseUint(c.QueryParam("block"), 10, 64)
		if err != nil || options.BlockNumber == 0 {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "block must be a positive decimal block number"})
		}
	}
	if c.QueryParams().Has("strictPrices") {
		options.StrictPrices, err = strconv.ParseBool(c.QueryParam("strictPrices"))
		if err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "strictPrices must be true or false"})
		}
	}
	var r *dto.StakeDAOCalculationResponse
	r, err = h.stakeDao.PrepareCalculation(c.Request().Context(), c.Param("network"), options)
	if err != nil {
		return calculationHTTPError(c, err)
	}
	return c.JSON(http.StatusOK, r)
}

// HandleCalculateStakeDAOPrepared advances the saved calculation without metadata rereads.
// @Summary Рассчитать цены LP и доходность StakeDAO (шаг 2, можно повторять)
// @ID calculateStakeDAOPrepared
// @Description Передайте calculationId из шага 1. Читает цены и ограниченную торговую историю на сохранённом блоке, использует уже прочитанные балансы и награды. За вызов выбирает до maxPrices корневых цен; этап цен до 60 секунд, история до 20 секунд, запрос до 90 секунд, отдельный RPC до 10 секунд. Повторный вызов продолжает pending/retryable без повторного чтения метаданных. До трёх попыток временных ошибок. status=complete означает окончание обработки, не поддержку всех APR/APY. strictPrices=false допускает свежие текущие API-котировки с собственным timestamp. Старый общий метод не изменён на этот режим.
// @Tags StakeDao
// @Produce json
// @Param network path string true "Сеть" Enums(ethereum)
// @Param calculationId path string true "calculationId из шага 1"
// @Param maxPrices query integer false "Максимум корневых цен за вызов, 1–32" default(8) minimum(1) maximum(32)
// @Success 200 {object} dto.StakeDAOCalculationResponse
// @Failure 400 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 409 {object} map[string]string
// @Failure 502 {object} map[string]string
// @Failure 504 {object} map[string]string
// @Router /reservesStakedao/{network}/calculations/{calculationId}/prices [post]
func (h *Handler) HandleCalculateStakeDAOPrepared(c echo.Context) error {
	limit := stakedao.DefaultCalculationPrices
	if c.QueryParams().Has("maxPrices") {
		var err error
		limit, err = strconv.Atoi(c.QueryParam("maxPrices"))
		if err != nil || limit < 1 || limit > stakedao.MaxCalculationPrices {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "maxPrices must be between 1 and 32"})
		}
	}
	r, err := h.stakeDao.CalculatePreparedPools(c.Request().Context(), c.Param("network"), c.Param("calculationId"), limit)
	if err != nil {
		return calculationHTTPError(c, err)
	}
	return c.JSON(http.StatusOK, r)
}

func calculationHTTPError(c echo.Context, err error) error {
	switch {
	case errors.Is(err, stakedao.ErrCalculationOptions):
		return c.JSON(http.StatusBadRequest, map[string]string{"error": stakedao.ErrCalculationOptions.Error()})
	case errors.Is(err, stakedao.ErrCalculationMissing):
		return c.JSON(http.StatusNotFound, map[string]string{"error": stakedao.ErrCalculationMissing.Error()})
	case errors.Is(err, stakedao.ErrCalculationBusy):
		return c.JSON(http.StatusConflict, map[string]string{"error": stakedao.ErrCalculationBusy.Error()})
	case errors.Is(err, stakedao.ErrCalculationSnapshot):
		return c.JSON(http.StatusConflict, map[string]string{"error": stakedao.ErrCalculationSnapshot.Error()})
	case errors.Is(err, stakedao.ErrCalculationCapacity):
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": stakedao.ErrCalculationCapacity.Error()})
	default:
		return stakeDAOHTTPError(c, err)
	}
}
