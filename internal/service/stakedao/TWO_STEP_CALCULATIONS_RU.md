# Ручная проверка StakeDAO двумя запросами

Новый режим отдельный от `GET /reservesStakedao/ethereum`. Он не запускает worker,
не создаёт заданий в Postgres и не требует миграций. Существующие PostgreSQL-реестры,
готовые BOLD-результаты и готовые weETH-оценки используются прежними читателями.

## Как проверить через Swagger

1. Открыть `http://localhost:8081/swagger/index.html#/StakeDao/prepareStakeDAOCalculation`.
   Метод `POST /reservesStakedao/{network}/calculations/prepare`.
   Сеть `ethereum`, `strictPrices=false`, `block` оставить пустым.
   Для первой проверки передать в `gauges`:

   ```text
   0x053df3e4D0CeD9a3Bf0494F97E83CE1f13BdC0E2,0x07a01471fA544D9C6531B631E6A96A79a9AD05E9,0xfB18127c1471131468a1AaD4785c19678e521D86
   ```

   Это gauge weETH/WETH, BOLD/USDC и cvxCRV/CRV, а не адреса LP.
   Ответ содержит `calculationId`, `status=ready_for_prices`, `blockNumber`,
   `blockHash`, балансы/ставки наград, `poolReads`, `expiresAt`.
   USD TVL/APR ещё не рассчитаны: `aprStatus=not_calculated`,
   `aprReasons=["calculation_pending"]`. Первый этап не запускает поиск цен,
   торговую историю или тяжёлую weETH-модель.

2. Открыть `http://localhost:8081/swagger/index.html#/StakeDao/calculateStakeDAOPrepared`.
   Метод `POST /reservesStakedao/{network}/calculations/{calculationId}/prices`.
   Вставить полученный `calculationId`, `maxPrices=8`, выполнить запрос.
   Ждать 10–15 секунд между шагами не требуется.

3. Смотреть `pools[].tvl`, `apr`, `aprReasons`, `yieldBreakdown`,
   `pools[].diagnostics.prices`, `priceResolution`, `lastStep`, `priceTasks`,
   `progress`. У BOLD исторический APR отдельно от текущего vault APR;
   у weETH сохранённая оценка имеет собственные границы периода.

   Если BOLD/USDC отклонён на `ma_last_time` с причиной
   `ema_observation_invalid_or_stale`, во втором ответе дополнительно появляется
   `pools[].diagnostics.boldPrice` у BOLD-пула. Подробности ниже.

4. Если `status=partial`, повторить **второй** POST с тем же ID.
   `progress.pendingPrices`, `retryablePrices` и `pendingHistory` показывают,
   что осталось. Готовые цены и метаданные не читаются повторно.
   Зависимости LP, найденные при другом расчёте в этом снимке, тоже учитываются.
   `maxPrices` ограничивает число корневых цен, а не RPC: один LP может потребовать
   несколько цен компонентов и чтений контрактов. Допустимо 1–32, по умолчанию 8.

После проверки трёх пулов повторить шаг 1 **без gauges**: читается весь реестр.
Для всего реестра два вида запросов сохраняются, но второй может потребоваться
повторить несколько раз. Снимок не обновляется на latest между вызовами.

## Ограничения тестового режима

- Снимок и приватный кэш котировок хранятся в памяти процесса 15 минут от окончания
  подготовки. Чтение/продолжение не продлевает срок. Не более 8 снимков одновременно,
  исходный JSON одного снимка до 8 MiB. Это не точная оценка потребления RAM: есть
  дополнительные структуры, котировки и временные копии ответов.
- После перезапуска приложения, истечения TTL или изменения хэша блока нужно
  повторить подготовку. При нескольких экземплярах приложения запросы должны
  попадать в тот же процесс: общий кэш здесь намеренно не реализован.
- Первый запрос использует прежний предел 5 минут для discovery/метаданных.
  Второй: до 90 секунд всего, до 60 секунд этапа цен, до 20 секунд истории.
  Один RPC имеет локальный таймаут до 10 секунд; общий RPS-ограничитель сохраняется.
- Нет фоновой обработки. Продолжение происходит только по второму POST.
- Временные ошибки цены повторяются до трёх попыток. Неподдержанные маршруты
  остаются unavailable с причиной; они не заменяются нулём или $1.
- `complete` означает, что очередь обработана, а не что поддержаны все модели
  APR/APY. `complete_with_unavailable_prices` означает завершение с отсутствующими
  ценами. Готовая цена, истёкшая до следующего вызова, не получает новый timestamp:
  причина `quote_expired_restart_prepare` предлагает подготовить новый снимок.
- `priceResolution` накопительный; `lastStep` относится только к последнему вызову.
  `priceTasks[].attempts` относится к прямым попыткам корневой цены; цена может
  появиться как зависимость и иметь ноль прямых попыток.
- Все ончейн-чтения привязаны к сохранённому блоку; его хэш проверяется перед
  расчётом и перед выдачей. `strictPrices=true` запрещает API и общий текущий кэш.
  Явный `block` автоматически включает strict. При `strictPrices=false` допускаются
  текущие API-цены четырёх разрешённых базовых токенов, в том числе опубликованные
  после подготовки: у них собственные `updatedAt`, `validUntil`, `blockNumber=0`.
  Такой результат не является полностью историческим USD-снимком.
- Параллельное продолжение одного ID возвращает 409; истёкший/неизвестный ID — 404;
  изменение блока — 409; заполненный кэш — 503. В ответы не попадают URL/ключи RPC.

## Файлы этой доработки

Новые:

- `internal/service/stakedao/calculations.go`
- `internal/service/stakedao/dto/calculations.go`
- `internal/service/stakedao/calculations_test.go`
- `internal/handler_stakedao_calculations.go`
- `internal/handler_stakedao_calculations_test.go`
- этот документ.

Обновлённые:

- `internal/service/stakedao/StkDaoSRV.go` — режим остановки после чтений и ссылка
  на кэш, обычный `GetPools` по-прежнему выполняет прежний полный путь.
- `internal/service/stakedao/loadBudgets.go` — отдельный бюджет нового режима,
  сохранение диагностик при частичной RPC-ошибке.
- `internal/service/stakedao/diagnostics.go` — выделен сбор ценовых доказательств
  из кэша без дополнительных чтений контрактов.
- `internal/service/stakedao/priceCache.go`, `apiFreshness.go` — явная политика
  текущих API-цен только для нового ручного режима.
- `internal/service/stakedao/registryLogSource.go` — локальный RPC-таймаут также
  для дополнительного провайдера логов на этапе подготовки.
- `internal/server.go` — две строки регистрации StakeDAO POST-маршрутов.
- `docs/docs.go`, `docs/swagger.json`, `docs/swagger.yaml` — новые методы Swagger
  и актуальные StakeDAO DTO, включая EMA и сохранённые оценки.

Нужно обновить **весь этот комплект**, а не один `calculations.go`.
Файлы Curve, общий модуль prices и схемы Postgres не изменяются.

## После пользовательской проверки

TODO: после проверки новых JSON на трёх пулах и всём реестре перенести основной
сервис на согласованный подход. Сейчас переключения общего GET нет. Использовать
общие функции чтения/оценки и решить, каким образом общий GET получает готовый
результат (последний ручной снимок или будущий планировщик). Не добавлять worker
автоматически и не переносить изменяемый клиент/ценовой кэш между разными блоками.

## Уточнение отказа BOLD на ma_last_time

Файл `boldPriceDiagnostics.go` дополняет **существующий второй POST**. Первый POST,
общий GET и маршруты других пулов не запускают эти дополнительные чтения.
Диагностика включается только для зарегистрированного BOLD/USDC из данного снимка,
если задача цены BOLD либо его LP содержит отказ `ema_observation_invalid_or_stale`
на `ma_last_time` контракта `0xefc6516323fbd28e80b85a497b65a86243a54b3e`.

На том же сохранённом блоке выполняются до трёх прямых `eth_call`:

- `ma_last_time()` — `maLastTimeRaw`, младшие 128 бит `priceTimestampRaw`,
  оставшиеся старшие биты `upper128BitsRaw` (они не используются для возраста цены).
- `ma_exp_time()` — `maExpTimeRaw`, `windowSeconds`, `windowStatus`.
- `price_oracle(0)` — `priceOracleRaw`, `oracleStatus`.

`uint256` сохраняются точными десятичными строками, без float64. Возраст считается
по `blockTimestamp`, не по времени второго HTTP-запроса `readAt`. Значения:

- `clockStatus=accepted` — только проверка времени прошла; это не подтверждает
  остальные требования к рыночной цене, ликвидности, нормализации или USD-якорю.
- `clockStatus=rejected`, `reason=timestamp_zero` — ценовая метка равна нулю.
- `reason=timestamp_out_of_range` — младшие 128 бит не помещаются в uint64;
  значение не усекается до 64 бит.
- `reason=timestamp_in_future` — метка позже времени блока, `ageSeconds=null`.
- `reason=observation_too_old` — `ageSeconds >= maxAgeSeconds`, сейчас лимит 7200.
- `clockStatus=unavailable`, `reason=ma_last_time_unavailable` — getter не удалось
  прочитать/декодировать; конкретная безопасная причина находится в `reads`.

`maxAgeSeconds=7200` отражает существующее правило приложения; `ma_exp_time`
является отдельным параметром сглаживания. Значение окна проверяется на прежний
диапазон 300–86400 секунд. `oracleStatus=positive` означает только положительное
значение getter, а не допуск USD-цены.

`status=complete` означает, что все три getter прочитаны и декодированы: при этом
`clockStatus` может быть `rejected`. `status=partial/unavailable` показывает
неполные чтения; `reads` содержит метод, безопасную причину, HTTP/RPC-код ошибки.
Тексты ошибок провайдера и URL RPC не включаются в JSON.

У дополнительных чтений отдельный общий бюджет до 6 секунд внутри прежнего
90-секундного HTTP-запроса, с резервом на оставшиеся этапы/проверку блока.
Готовая диагностика сохраняется в памяти данного расчёта: повторный POST возвращает
`cacheHit=true`, сохраняя исходные `readAt`, блок и значения. Для неполных чтений
можно повторить второй POST; максимум три серии чтений (`readAttempt`,
`maxReadAttempts`), даже если очередь цен уже завершена. Отсутствие свежей цены
не вызывает бесконечных повторов. Для нового блока повторите первый POST.

Диагностика не записывает котировку в PriceCache, не меняет лимит свежести,
не включает отклонённую цену в TVL/APR и не подменяет цену BOLD значением $1.
Она возвращается только после общей проверки хэша блока второго метода.

Для этой доработки нужно обновить весь комплект:

- новые `internal/service/stakedao/boldPriceDiagnostics.go`,
  `internal/service/stakedao/boldPriceDiagnostics_test.go`,
  `internal/service/stakedao/dto/boldPrice.go`;
- изменённые `internal/service/stakedao/calculations.go`,
  `internal/service/stakedao/dto/diagnostics.go`, этот документ;
- `docs/docs.go`, `docs/swagger.json`, `docs/swagger.yaml`.

Новые маршруты, параметры Swagger, миграции и изменения общего модуля prices
для этой диагностики не требуются.

Исходник `price_oracle(0)`, все пути обновления `ma_last_time` и проверка событий
пользовательского блока разобраны в [BOLD_ORACLE_SEMANTICS_RU.md](BOLD_ORACLE_SEMANTICS_RU.md).
Вызов view-оракула пересчитывает EMA к времени блока, но не создаёт новое наблюдение.

Экспериментальный допуск старой EMA при ончейн-подтверждении медианой Uniswap
подключён только к второму POST. Условия, параметры и тестирование:
[BOLD_CONFIRMATION_RU.md](BOLD_CONFIRMATION_RU.md).
