# EMA-маршруты msETH, msUSD, OETH и cvxCRV

Основная реализация находится в отдельном `emaPriceRoutes.go`, DTO диагностики —
в `dto/emaRoutes.go`. Интеграция выполнена только в StakeDAO; Curve, общий
`internal/service/prices`, handler, generated Swagger и SQL не изменялись.
Фактический JSON существующих Swagger endpoints содержит новые поля.

## Формулы и источники

| Токен | Reference-пул | Coin 0 / coin 1 | Функция | Формула USD |
|---|---|---|---|---|
| msETH `0x64351fc9810adad17a690e4e1717df5e7e085160` | `0xa4c567c662349bec3d0fb94c4e7f85ba95e208e4` | msETH / WETH | `price_oracle()` | `ETH/USD / (EMA/1e18)` |
| msUSD `0xab5eb14c09d416f0ac63661e57edb7aecdb9befa` | `0x9a9e2e70919c75d80aaaa1d483c46cdbb8ac4d1b` | frxUSD / msUSD | `price_oracle(0)` | `frxUSD/USD * (EMA/1e18)` |
| OETH `0x856c4efb76c1d1ae02e20ceb03a2a6a08b0b8dc3` | `0xcc7d5785ad5755b6164e21495e07adb0ff11c2a8` | OETH / WETH | `price_oracle(0)` | `ETH/USD / (EMA/1e18)` |
| cvxCRV `0x62b9c7356a2dc64a1969e19c23e4f579f9810aa7` | `0x971add32ea87f10bd192671630be3be8a11b8623` | CRV / cvxCRV | `price_oracle()` | `CRV/USD * (EMA/1e18)` |

Источник котировки — `stakedao_curve_ema_usd`. Протокольный peg Metronome,
условная цена $1/1 ETH, rebasing credits OETH и Reserve NAV здесь не используются.
API для этих EMA-токенов не добавлен. Предыдущий HTTP-предел 60 минут для
OUSD/VUSD/alUSD/USD3 сохранён отдельно.

USD-anchors:

- ETH/USD: `0x5f4ec3df9cbd43714fe2740f5e3616155c5b8419`, description `ETH / USD`;
- frxUSD/USD: `0x62a897c3e81d809c7444bb63d7d51e1f2ebb6c3d`, description `frxUSD / USD`.
- CRV/USD: `0xda0da298550e8e449b935cea865c8100f3ca1b73`, description `CRV / USD`.

## Проверки

- Ethereum chain ID=1 и фиксированные block/timestamp запроса.
- Runtime code hash исследованного reference-пула; для msETH и cvxCRV также code hash
  реализации минимального клона. Неизвестный код отклоняется.
- Точное соответствие coins, их порядка и decimals=18.
- У NG — `N_COINS=2`, `stored_rates=[1e18,1e18]`.
- У plain msETH/WETH и CRV/cvxCRV нормализация подтверждена отдельно по immutable
  initialization/storage и закреплённому коду; rates не выводятся из peg.
- `ma_exp_time` от 300 до 86400 секунд, EMA строго положительно.
- Наблюдение — младшие 128 бит `ma_last_time`, без усечения больших значений.
  Оно не должно быть нулевым/будущим; возраст строго меньше 7200 секунд.
- У anchor проверяются description, decimals=8, положительный answer,
  round/answeredInRound, startedAt/updatedAt и возраст меньше 25 часов.
  Это та же явная политика heartbeat плюс запас, что у существующего движка.
- По рассчитанным ценам каждая сторона reference-пула должна содержать
  не менее $100000. Это порог пригодности маршрута, не гарантия отсутствия
  манипуляций или ликвидности всех связанных vault.

Все `eth_call` и `eth_getCode` привязаны к выбранному блоку. Запрос не вызывает
транзакций и не использует API для ремонта непригодного EMA.
HTTP/transport отказы сохраняют RPC-ошибку основного запроса; тела ответа,
provider URL и credentials в диагностический DTO не копируются.

## Подключение к LP и кэшу

Локальный Store-адаптер разрешает цену исследованного компонента при чтении
зависимостей существующим ContractSource. Поэтому новая цена работает также
в расчёте NAV LP, а не только при прямом запросе msETH/msUSD/OETH.
Общий движок Curve/prices не редактируется.

Один токен рассчитывается один раз за цикл запроса; параллельные потребители
переиспользуют завершённый результат. Промах для других токенов не сканирует
автоматически все EMA-источники. Готовые EMA-котировки и неизменяемые
данные их происхождения хранятся отдельно в памяти, максимум четыре записи.
Непроверенные старые котировки/peg из общего Provider для этих адресов
не подставляются вместо EMA.

Срок кэша не более 15 минут. `validUntil` дополнительно ограничен окончанием
срока EMA-наблюдения и anchor. LP наследует срок компонента. Чтение кэша срок
не продлевает; на тёплом кэше новых RPC-проверок кода/оракулов нет.

`strictPrices=true` и явный `block` используют новый локальный изолированный
контрактный provider с теми же EMA-маршрутами. У него нет общего кэша/API,
свежесть проверяется по времени выбранного исторического блока. Финальная
проверка block hash в основном сервисе сохранена.

## Swagger

Для **cvxCRV/CRV** использовать существующий diagnostics:

```text
http://localhost:8081/reservesStakedao/ethereum/diagnostics?gauges=0xfb18127c1471131468a1aad4785c19678e521d86&strictPrices=true
```

`block` и `weethFeeDays` оставить пустыми. Смотреть `priceResolution.emaRoutes[]`:
token=cvxCRV, source=stakedao_curve_ema_usd, formula=anchor_usd * (ema_raw / 1e18).
Далее — `pools[].tvl`, `apr`, `aprReasons`, `diagnostics.prices` с ценой LP
и source=curve_metaregistry_nav. При stale/недостаточной ликвидности или
непригодном anchor цена остаётся недоступной с конкретной причиной.
Добавление цены не реализует торговую APY этого пула.

Проверка предыдущих трёх маршрутов:

Вызвать существующий метод:

```text
GET /reservesStakedao/ethereum/diagnostics
```

Параметры:

```text
network: ethereum
gauges: 0x4e227d29b33b77113f84bcc189a6f886755a1f24,0x6a253c9fe5aaff662e072aa694ce53b917adb278,0x36cc1d791704445a5b6b9c36a667e511d4702f3f
block: пусто
strictPrices: true
weethFeeDays: пусто
```

Это соответственно **msETH/WETH**, **frxUSD/msUSD**, **OETH/WETH**.
Если gauges указаны, limit не определяет выбор пулов. Не подставлять LP-адреса
вместо gauge. Для текущего блока строгий режим обеспечивает новое чтение
без тёплого общего кэша; для старого блока нужны исторические RPC-возможности.

Полный URL:

```text
http://localhost:8081/reservesStakedao/ethereum/diagnostics?gauges=0x4e227d29b33b77113f84bcc189a6f886755a1f24,0x6a253c9fe5aaff662e072aa694ce53b917adb278,0x36cc1d791704445a5b6b9c36a667e511d4702f3f&strictPrices=true
```

Проверять в ответе:

- `priceResolution.emaRoutes[]` — сами EMA-маршруты и проверки;
- `priceResolution.tokens[]` — результат корневой цены LP/токена;
- `pools[].tvl`, `apr`, `aprReasons` — итог использования цены;
- `pools[].diagnostics.prices[]` — использованную цену и источник.

Для общего метода использовать `GET /reservesStakedao/ethereum?details=true`.
Если весь корневой маршрут LP не был запущен за общий бюджет, EMA-компонент
может отсутствовать в emaRoutes: это не результат отдельной проверки источника.
Не добавлен фоновый обход всех EMA или увеличение общего 120-секундного бюджета.

## Поля JSON

Каждая запись `priceResolution.emaRoutes[]` содержит token/pool/source,
blockNumber, requestedBlockNumber, status, reason, cacheHit, formula,
codeVerified, normalization, rates, emaRaw, observationTimestamp,
observationAgeSeconds, ageReferenceTimestamp, maxObservationAgeSeconds,
windowSeconds, minimumSideUsd, sides, anchor, usd и validUntil.

`blockNumber` — блок фактического расчёта котировки. При cacheHit он может
отличаться от requestedBlockNumber; исходные цена и deadline сохраняются.
Возраст наблюдения/anchor пересчитывается относительно ageReferenceTimestamp
запрашиваемого snapshot, не времени скачивания JSON.
Anchor содержит feed, decimals, roundId, usd, updatedAt, ageSeconds,
maxAgeSeconds, validUntil. `sides` показывает raw balances и их USD-оценку.
У неуспешной записи USD отсутствует, а частично прочитанные данные сохранены.

Основные причины:

| reason | Значение |
|---|---|
| `ema_observation_invalid_or_stale` | Невалидное или устаревшее EMA-наблюдение |
| `ema_liquidity_below_minimum` | Не прошла ликвидность одной из сторон |
| `ema_dynamic_rates_unsupported` | Нормализация отличается от проверенной |
| `ema_coin_identity_mismatch` | Не те монеты/не тот порядок |
| `ema_unreviewed_code` | Код не соответствует исследованной реализации |
| `ema_anchor_round_invalid` / `ema_anchor_stale` | Проблема USD-anchor |
| `ema_invalid_abi_data` | Ответ не соответствует ABI |
| `rpc_http_error` / `rpc_transport_error` | Ошибка провайдера |

При ошибке не подставляется протокольная цена Metronome или константа.
Наличие пригодной цены базового токена не гарантирует поддержку любой модели LP.

## Файлы для переноса

### Если после замены одного файла нет EMA-диагностики

В присланном ответе `response_1797861870935.json` были `strictPrices=true`,
CRV/USD и asset_price_missing, но отсутствовали `poolReads`, `priceResolution`
и `emaRoutes`. В приложенном логе также не было `pool_reads_done` и
`price_resolution_done`. Такой ответ не соответствует полному актуальному
диагностическому пути этого репозитория. Он сам по себе не доказывает stale EMA,
нехватку ликвидности или отказ проверки code hash.

Наиболее вероятна неполная поставка/запуск другой сборки, в частности старой
ветки строгих цен. В `StkDaoSRV.go` должно быть:

```go
if sample != nil && sample.strictPrices {
    s.prices = newStakeDAOSnapshotPrices(header.Time)
}
```

Прежний `prices.NewSnapshotPriceService(header.Time)` создаёт общий контрактный
provider, который не знает локального реестра `stakeDAOEMARoutes`. Добавление
записи только в `emaPriceRoutes.go` такую ветку не подключит.

Также `StkDaoSRV.go` должен вызывать `resolvePoolPrices` и присваивать результат
`response.PriceResolution`, а DTO должен содержать поля PoolReads/PriceResolution.
Обновить шесть runtime-файлов ниже из **одной** версии, пересобрать и перезапустить
приложение из нужного каталога проекта. Проверить, что запрос на 8081 обслуживает
пересобранный процесс, а не другая run configuration/копия проекта.

Повторить тот же cvxCRV diagnostics. У полного актуального пути появятся
`poolReads` и `priceResolution`; при попытке cvxCRV-маршрута — запись в
`priceResolution.emaRoutes[]` с available или конкретным reason. Отсутствие
этих полей следует решить до интерпретации пригодности самого EMA.

Регрессионный тест `TestStakeDAOCvxCRVStrictDiagnosticsSelectsLocalEMAProvider`
проверяет именно публичный входной метод `GetGaugeDiagnosticsAt`, выбор локального
EMA в strict-режиме и сериализацию трёх диагностических полей. Его mock намеренно
возвращает неизвестный код: отказ `ema_unreviewed_code` доказывает, что выбран
EMA-путь; старая общая ветка этого теста не пройдёт. Это проверка подключения,
не доказательство пригодности источника в пользовательском snapshot.

### Полный совместимый комплект

Если предыдущая EMA-версия (msETH/msUSD/OETH) уже установлена полностью,
для добавления cvxCRV достаточно обновить **только**
`internal/service/stakedao/emaPriceRoutes.go`. DTO, интеграция в основной
сервис, кэш и JSON-поля остаются совместимыми. Новая миграция не нужна.
`emaPriceRoutes_test.go` и Markdown обновлены дополнительно для проверки/инструкции.

Для проекта без полного предыдущего EMA-комплекта:

Обновить все шесть runtime-файлов вместе:

1. `internal/service/stakedao/emaPriceRoutes.go` — новый, основная логика;
2. `internal/service/stakedao/dto/emaRoutes.go` — новый DTO;
3. `internal/service/stakedao/priceCache.go`;
4. `internal/service/stakedao/loadBudgets.go`;
5. `internal/service/stakedao/StkDaoSRV.go`;
6. `internal/service/stakedao/dto/stakeDaoDTO.go`.

Новых миграций/переменных окружения нет. Тесты `emaPriceRoutes_test.go` и этот
Markdown можно перенести для проверки и инструкции; для компиляции они не нужны.
Generated Swagger schema не менялась; новые поля возвращаются фактическим JSON.

## Проверки реализации

Тесты проверяют все четыре маршрута/формулы, JSON диагностики, холодный/тёплый
кэш, concurrent dependency deduplication, historical snapshot, отказы кода,
времени, монет, нормализации, ликвидности, anchor, транспортные ошибки и отсутствие
утечки provider-body. Интеграционный тест проводит EMA-цену через реальный общий
ContractSource в NAV LP и проверяет истечение LP вместе с зависимостью.
RPC в этих тестах контролируемый; пользовательский полный endpoint не запускался.
Отдельный тест cvxCRV проводит его дисконт через реальный MetaRegistry NAV
в текущем и строгом историческом режиме, проверяет срок LP и отказ stale EMA.
