# weETH/WETH: события ликвидности и завершение полного запроса

## Что изменилось 3 декабря 2026

`weethLiquidity.go` читает стандартные `Transfer(address,address,uint256)` LP
контракта `0xdb74dfdd3bb46be8ce6c33dc9d82777bcfc3ded5`. Выпуск LP имеет
нулевой from, сжигание — нулевой to. Обычный перевод LP между держателями
не изменяет капитал пула и отфильтровывается. CurveStableSwapNG выполняет эти
mint/burn внутри операций добавления/удаления ликвидности; см.
[официальный исходник](https://github.com/curvefi/stableswap-ng/blob/main/contracts/main/CurveStableSwapNG.vy),
`add_liquidity`, `_burnFrom` и функции remove_liquidity.

Ответ `diagnostics.weethFees.historical.liquidity` содержит:

- `events`: mint/burn, block/hash/timestamp, transactionHash/index, logIndex,
  provider, LPAmount, точное supplyBefore/supplyAfter;
- `blockStates`: капитал до и после блока двух крупнейших операций,
  `blockCapitalDeltaEth` — **суммарное изменение за блок**, а не атрибуция
  каждого wei одному событию; другие обмены и oracle updates этого блока
  тоже могут влиять на разность;
- `storage`: сохранённые/полученные события и диапазоны отдельного LP-потока;
- `status`, `reasons`, `source`, `rangesRead`.

Из пользовательского JSON известен интервал 26446851–26449991 с падением
примерно на 425 ETH. Точный tx/block ещё не получен из этой среды: публичные
эксплореры/RPC отвечают HTTP 403. Новый запрос ищет фактические mint/burn
через настроенный STAKEDAO_ETHEREUM_LOGS_RPC_URL, без хардкода предполагаемой
транзакции или причины вывода.

## Как капитал применяется к обмену

Исторические срезы дополнены `totalSupply()` и проверкой LP decimals=18.
Все LP mint/burn окна (startBlock,endBlock] воспроизводятся в порядке
blockNumber/logIndex. Путь сверяется с totalSupply каждого среза; неизвестное
изменение supply, конфликт позиции или хэша делает новую оценку unavailable.

```text
unitCapital_i = capitalETH_i / lpSupply_i
unitCapital_at_swap = linear_interpolation(unitCapital_left, unitCapital_right)
lpSupply_at_swap = startingSupply + signed mint/burn before that swap log
capitalETH_at_swap = unitCapital_at_swap * lpSupply_at_swap
feeReturn = sum(estimatedSwapFeeETH / capitalETH_at_swap)
```

Это устраняет плавное размазывание изменения количества LP на весь интервал.
Если swap и burn находятся в одном блоке, используются их реальные logIndex:
обмен до burn получает прежний supply, после burn — уменьшенный. Равные
позиции/неправильный transactionIndex отвергаются.

Остаются до 17 базовых срезов. Для двух крупнейших блоков дополнительно
читаются состояния b-1 и b (до четырёх срезов); итоговый sampleCount может
достигать 21. До публикации повторно сверяются все hashes. Параметры динамической
комиссии и стоимость единицы LP между срезами остаются оценочными. Доход от
комиссий liquidity operations не добавляется; рост курса weETH не считается
самостоятельной торговой прибылью. Верхняя подтверждённая apy остаётся null.

## Существующий Postgres без миграции

Используются прежние SyncSwapEvents и таблицы 000002. Поток LP Transfer
отделён от TokenExchange по event_topic; его покрытие, cursor и блокировки
независимы. В БД сохраняются только mint/burn; успешно прочитанные пустые
диапазоны также учитываются.

Для сохранения ограничения event_data=128 bytes LP-поток использует отдельный
проверяемый формат: receiver[32] + amount[32] + format_tag[32] + reserved_zero[32].
Sender хранится в существующем buyer_address. Восстановление возвращает обычный
Transfer log с тремя topics и data[32]. Старые TokenExchange data[128] не меняются.
Реализация Encode/DecodeStoredPoolEvent проверяет pool/chain, tag и padding.
Новых DDL, миграций, Docker или отдельной БД нет. Проверено на отдельном Postgres.

Без поддержанного SwapStore полный скачанный список mint/burn хранится в
ограниченном кэше памяти (8 окон); headers и supply проверяются заново. Готовые
оценки по-прежнему живут в памяти процесса, сами swaps и mint/burn с Postgres
сохраняются между перезапусками. Лимит LP-операций — 128 на окно. Частично
скачанные диапазоны не выдаются за отсутствие ликвидности. Бюджет 300 RPC
общий; LP-чтение оставляет резерв сверкам и финальной проверке ответа.

## Общий метод: ограничение этапа цен

Лог от пользователя уже прошёл registry и загрузил 370 пулов; HTTP 504 возник
на stage=prices, когда общий deadline 5 минут был исчерпан. contract_revert
при поиске feed/интерфейса не означает, что весь запрос должен упасть.

В loadBudgets.go поиск цен получает до 2 минут и останавливается не позднее
чем за минуту до родительского deadline. Если времени уже меньше, используются
готовые котировки без нового поиска. Сначала разрешаются наиболее часто используемые токены.
Готовые котировки сохраняются с исходными UpdatedAt/ValidUntil. Если истёк
только бюджет этапа, выполняется оценка доступных данных и завершается ответ
с `priceResolution.status=partial`, reason=price_resolution_budget_exceeded,
`tokensRequested`, `tokensAvailable`, `budgetSeconds`, `elapsedMilliseconds`.
Этот компонент есть и в компактном ответе, поля самих пулов не менялись.

Неполученная цена/доходность остаётся null с причиной, а не превращается в 0.
Жёсткий отказ провайдера (например HTTP 402) по-прежнему завершает загрузку
ошибкой. Отмена/истечение родительского запроса также сохраняет ошибку.
На обычную торговую историю отводится максимум 45 секунд, с резервом 5 секунд
финальной проверке snapshot. Недоступные APY получают причину ограничения.
Полнота всех цен не обещается: это полезный частичный ответ вместо потери
всех уже загруженных пулов. Повторный запрос использует готовые цены в памяти.

## Проверка в Swagger

Сначала тот же diagnostics для сравнения:

```text
gauges = 0x053df3e4D0CeD9a3Bf0494F97E83CE1f13BdC0E2
block = 26478253
strictPrices = true
weethFeeDays = 7
```

Нужны state RPC с историческим eth_call (Alchemy) и logs RPC с диапазоном
1500 блоков (GetBlock), как в последнем успешном запуске. Смотреть
`yieldBreakdown.trading.estimate.liquidity.events` и `blockStates`.
Затем общий `/reservesStakedao/ethereum?details=true`: проверить
priceResolution и готовую weETH-оценку с явным историческим периодом.

Локальные проверки включают swap до/после burn в одном блоке, пропущенный burn,
обычные LP-переводы, повреждённый storage tag, PostgreSQL round trip, сохранение
котировок при cutoff, нормальное завершение полного запроса и сохранение
родительской отмены/провайдерских отказов. Источник транзакции на реальной сети
из этой среды пока не проверен из-за HTTP 403.
