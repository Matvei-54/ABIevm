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

API подключён для четырёх проверенных Ethereum-адресов базовых токенов:

| Токен | Адрес |
|---|---|
| OUSD | 0x2a8e1e676ec238d8a992307b495b45b3feaa5e86 |
| VUSD | 0xca83dde9c22254f58e771be5e157773212acbac3 |
| alUSD | 0xbc6da0fe9ad5f3b0d58160288917aa56653660e9 |
| USD3 | 0x0d86883faf4ffd7aeb116390af37746f45b6f378 |

При первом промахе одного из этих компонентов за цикл EnsurePricesAt существующий
prices.LlamaSource получает недостающие котировки одним пакетом. Остальные
workers этого запроса переиспользуют результат. GetTokenPrice/GetTokenQuote сами
HTTP не запускают. За пределами четырёх адресов прежние контрактные маршруты
сохраняются. LP NAV рассчитывается существующим ContractSource с этими ценами
компонентов. Поддержка Curve metapool не добавлялась.

Проверяются точный ключ ethereum:address в ответе, положительная цена и timestamp.
Для этих четырёх API-котировок максимальный возраст — 60 минут; допустимое
опережение часов — до одной минуты. До 15 минут включительно — fresh,
после 15 и до 60 минут — delayed; в 60 минут котировка уже истекает.
ValidUntil = исходный UpdatedAt + 60 минут. Нулевые, отсутствующие, устаревшие,
неверно адресованные и неподходящие по времени котировки не заменяются на $1.
HTTP-ошибка не превращается в цену: далее может сработать прежний контрактный путь.

source для API — defillama_current, BlockNumber=0: HTTP-котировка не привязана
к EVM-блоку. В строгих запросах strictPrices=true и в запросах с block работает
изолированный прежний контрактный источник, без этого HTTP-кэша.

priceResolution.apiPrices показывает результат проверки при загрузке или чтении
кэша: available/cache_hit/unavailable, usd,
updatedAt, validUntil, source, ageSeconds, freshnessStatus, maxAgeSeconds и reason.
В diagnostics.prices видны также
использованные цены компонентов. Это не данные Curve PriceCache.

Политика вынесена в [apiFreshness.go](apiFreshness.go).
[Границы срока, использование в LP и проверка через Swagger](API_FRESHNESS_RU.md).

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
