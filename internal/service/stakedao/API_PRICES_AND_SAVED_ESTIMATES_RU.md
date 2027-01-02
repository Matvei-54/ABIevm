Цены API и сохранённые оценки weETH
=================================

Изменения ограничены internal/service/stakedao и internal/repository/stakedao.
Curve, общий prices/llamaSource.go, handler, cmd и generated Swagger не менялись.
Существующие Swagger endpoints возвращают новые поля в фактическом JSON ответа.

Цены
----

priceCache.go подключается внутри NewStakeDAOService. Сначала проверяются
котировки переданного общего Provider и локальный PriceCache StakeDAO.
Кэш хранит prices.Quote: USD, Source, UpdatedAt, ValidUntil, BlockNumber и Components.
UpdatedAt остаётся исходным временем котировки, а не временем HTTP-загрузки.

Старый Curve PriceCache хранит float64 без времени/источника. Эти числа не
подставляются как проверенные свежие цены, сам Curve не изменяется.

Для семи разрешённых Ethereum-адресов (OUSD, VUSD, alUSD, USD3, BOLD,
msETH, msUSD) при промахе кэша сначала выполняется контрактный маршрут.
После отказа — DeFiLlama, затем CoinGecko при отсутствии/устаревании/ошибке
первого API. Поиска по symbol и подстановки $1 нет.

В пределах одного EnsurePricesAt конкурентные запросы одного токена и его LP
разделяют одну попытку цепочки. HTTP запускается только для нужного токена,
без прежней упреждающей загрузки четырёх адресов. GetTokenPrice/GetTokenQuote
и чтение диагностики сами HTTP не запускают.

API USD > 0, timestamp ненулевой, возраст строго меньше часа, допустимое
опережение часов — до минуты. Исходные UpdatedAt и ValidUntil сохраняются.
source = defillama_current / coingecko_current, BlockNumber=0.
LP NAV считается из контрактных balances/totalSupply; готовая цена LP из API
не подставляется. Поддержка Curve metapool этим изменением не добавляется.

В strictPrices=true / при явном block текущие HTTP-котировки и их кэш
запрещены. Фиксированный блок и актуальность сейчас остаются разными проверками.

priceResolution.apiPrices хранит отдельную запись на каждую пару
(token, source), включая отказ DeFiLlama и успех CoinGecko. В diagnostics.prices
виден источник, реально использованный для LP/TVL/APR.

[Точная настройка, адреса и проверка через Swagger](API_FALLBACK_CHAIN_RU.md).
[Границы свежести](API_FRESHNESS_RU.md).

Оценки weETH в Postgres
----------------------

historical_fee_estimate_not_cached означает отсутствие готовой подходящей
оценки комиссий weETH, а не отсутствие USD-цены. weETH-модель считает доходность
в ETH; подключение USD API само по себе её не рассчитывает.

Используется существующий RegistryPostgres и тот же DATABASE_URL. Отдельная
база/новое подключение не нужны. Один раз применить к этой базе файл:

internal/repository/stakedao/migrations/000004_fee_estimates.up.sql

Приложение DDL автоматически не выполняет. Без миграции сервер продолжает
работать; компонент сообщает fee_estimate_schema_unavailable_apply_000004.

В таблице stakedao_fee_estimates хранятся индексируемые координаты сети,
пула/gauge, версии модели, окна, конечного блока/хэша/времени и JSONB payload.
Payload — FeeEstimateRecord с полной завершённой WeETHHistoricalFeeEstimate:
оценочные APR/APY, период, образцы состояний, LP mint/burn, допущения и причины.
Это готовый результат; сырые события swap/LP продолжают храниться прежним способом.

Сохраняются только завершённые проверенные оценки. Повторный расчёт того же
hash/window/version обновляет запись. Транзакция также оставляет 32 последних
результата на окно 1/7/30 дней: максимум 96 записей для текущего пула/версии.
При изменении смысла модели нужны новая FeeEstimateVersion, соответствующая
валидация и миграция ограничения model_version.

Одна из пользовательских оценок с 61 LP-событием и 21 срезом занимает около
35,5 КБ JSON; измерено на локальном PostgreSQL: 13 563 байта хранения payload.
96 аналогичных результатов — примерно 1,3 МБ payload плюс индексы/служебные данные.
Размер отдельного payload ограничен 512 КиБ. Это лимит логических данных;
физический объём зависит также от TOAST, индексов, MVCC и autovacuum.
Готовые оценки старше последних 32 на окно не сохраняются бесконечно.

Проверка через Swagger
---------------------

1. Применить миграцию в имеющейся базе. Убедиться, что приложение использует
   тот же DATABASE_URL и RegistryPostgres.
2. Один раз выполнить diagnostics для gauge
   0x053df3e4D0CeD9a3Bf0494F97E83CE1f13BdC0E2 с weethFeeDays=7.
   block можно оставить пустым. Этот расчёт требует доступной истории RPC.
3. Проверить diagnostics.weethFees.historical.storage:
   backend=postgres, status=saved. При сбое записи полноценный расчёт остаётся
   в памяти, а status=unavailable и reason объясняют проблему сохранения.
4. После перезапуска вызвать обычный метод с details=true. Сохранённая оценка
   появится в yieldBreakdown.trading.estimate, storage.status=loaded.

Обычный метод выбирает наиболее поздний результат не позже запрошенного блока
и времени, проверяет версию/целостность модели и канонический конечный block hash.
Он не запускает повторное сканирование и не рассчитывает отсутствующую оценку.
Если ни одного успешного расчёта ещё не было, запись сама не появится: остаётся
historical_fee_estimate_not_cached. Фоновый пересчёт в этой доработке не добавлен.

Верхнее apy остаётся null: оценочная доходность не выдаётся за подтверждённую.
Читать estimatedApr и estimatedApy внутри yieldBreakdown.trading.estimate.
Исторические значения не прибавляются к текущему CRV APR.

Для обновления нужны runtime-файлы:

- internal/service/stakedao/StkDaoSRV.go
- internal/service/stakedao/priceCache.go (новый)
- internal/service/stakedao/loadBudgets.go
- internal/service/stakedao/feeEstimateStore.go (новый)
- internal/service/stakedao/tradingHistory.go
- internal/service/stakedao/weethFeeModel.go
- internal/service/stakedao/weethHistoricalFees.go
- internal/service/stakedao/dto/stakeDaoDTO.go
- internal/service/stakedao/dto/diagnostics.go
- internal/repository/stakedao/feeEstimates.go (новый)
- internal/repository/stakedao/migrations/000004_fee_estimates.up.sql (новый)

Тесты в тех же директориях приложены отдельно; generated Swagger не требуется
заменять для чтения новых полей тела ответа.
