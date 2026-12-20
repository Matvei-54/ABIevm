# Ценовой маршрут cvxCRV/CRV

Маршрут интегрирован четвёртой записью в локальный `emaPriceRoutes.go` StakeDAO.
[Проверка через Swagger и совместимость файлов](EMA_PRICE_ROUTES_RU.md).
Ниже — результаты исследования, на основании которых подключён источник.
[Сохранённые публичные наблюдения](CVXCRV_PRICE_RESEARCH.json).

## Контракты

| Роль | Адрес |
|---|---|
| StakeDAO gauge | `0xfb18127c1471131468a1aad4785c19678e521d86` |
| LP и reference-пул | `0x971add32ea87f10bd192671630be3be8a11b8623` |
| CRV, coin 0 | `0xd533a949740bb3306d119cc777fa900ba034cd52` |
| cvxCRV, coin 1 | `0x62b9c7356a2dc64a1969e19c23e4f579f9810aa7` |
| Chainlink CRV/USD | `0xda0da298550e8e449b935cea865c8100f3ca1b73` |

Публичный MetaRegistry подтвердил:

- `get_pool_from_lp_token(LP)` и `get_lp_token(pool)` возвращают указанный LP;
- `is_meta(pool)=false`, `get_n_coins(pool)=2`;
- прямые `coins(0/1)` соответствуют CRV/cvxCRV;
- оба токена и LP имеют decimals=18.

Поэтому структура LP подходит уже существующему `ContractSource.metaPool`.
Новую модель LP писать не требуется для устранения известного препятствия.

## Почему нет цены

Верифицированный cvxCRV — обычный ERC-20 с operator mint/burn, не ERC-4626.
`asset()` отклоняется. FeedRegistry.getFeed(cvxCRV, USD) вернул `Feed not found`.
Дополнительно проверены пары cvxCRV/CRV и cvxCRV/ETH в том же реестре: feed не найден.
Это не исчерпывающий поиск всех возможных standalone feeds.

До этой интеграции в `prices/pinnedRoutes.go` и локальном `stakeDAOEMARoutes`
не было cvxCRV. Универсальный поиск не располагал проверенным способом получить
USD-цену этого компонента, даже при известной цене CRV. Пользовательский JSON
содержал asset_price_missing без `priceResolution.tokens`; его конкретный
первый отказ не был экспортирован. Исследование отдельно подтверждает
отсутствующий компонент и способ его оценки.

## Формулы

У этого пула **coin 0 = CRV, coin 1 = cvxCRV**, независимо от порядка тикеров
в имени vault. `price_oracle()` возвращает CRV за cvxCRV с масштабом 1e18.

```text
CRV_USD    = latestRoundData(CRV/USD).answer / 10^feedDecimals
cvxCRV_USD = (pool.price_oracle() / 1e18) * CRV_USD

LP_USD = (balance_CRV * CRV_USD + balance_cvxCRV * cvxCRV_USD) / LP_totalSupply
```

Balances и supply в формуле уже приведены к целым токенам по decimals.
Инверсия EMA для cvxCRV здесь не нужна. Фиксированный курс 1:1 к CRV не используется.
Использование EMA этого же reference-пула не создаёт рекурсии: EMA читается
напрямую и зависит от независимого CRV/USD anchor, а не от вычисляемой LP-цены.

## Наблюдавшиеся значения

Последовательные чтения `latest`, около блока **26663633**:

| Параметр | Результат |
|---|---:|
| `price_oracle()` | 427016833334531297 |
| cvxCRV в CRV | 0,4270168333 |
| CRV/USD | $0,13672083 |
| cvxCRV/USD по EMA | $0,05838210 |
| Возраст EMA относительно исследовательского head | 1020 секунд |
| `ma_exp_time()` | 2597 секунд |
| Возраст Chainlink round | 20940 секунд |
| CRV в пуле | 2216633,6792 |
| cvxCRV в пуле | 54750381,0523 |
| Стоимость стороны CRV | ≈ $303060 |
| Стоимость стороны cvxCRV | ≈ $3196442 |
| Расчётный NAV LP | ≈ $0,06585382 |

По текущей политике проходят возраст EMA < 2 часов, окно 300–86400 секунд,
anchor < 25 часов и минимум $100000 на каждой стороне. Ликвидность здесь
несбалансирована; порог не является гарантией отсутствия манипуляций.

Chainlink: `description="CRV / USD"`, decimals=8, roundId=answeredInRound=23196,
startedAt=1797652991, updatedAt=1797653003, answer=13672083. Значения положительны,
timestamps согласованы с исследовательским head.

DeFiLlama в той же исследовательской сессии вернул cvxCRV около $0,060274,
но timestamp котировки был старше head на 6256 секунд. Такое сравнение не
является синхронной независимой валидацией: котировка старше часа, источники
агрегатора могут пересекаться с Curve. Она не использована в формуле маршрута.

Курс 1 cvxCRV = 1 CRV в этой проверке завысил бы цену cvxCRV примерно в 2,34 раза.
Это особенно существенно для LP, где большая часть активов — cvxCRV.

## Нормализация и код

Проверены верифицированный Vyper v6 plain-pool и фактический runtime:

- pool code hash:
  `0x148d1345059482faa8834aff0630c9a4b47393df8edf9d99605b8f2f04752f62`;
- minimal-clone implementation:
  `0xc629a01ec23ab04e1050500a3717a2a5c0701497`;
- implementation code hash:
  `0x992effe83a11d642ce410a6512930f6d6d535c0ad99c3bebd3d9f447aae2ce06`.

Эта реализация совпала с уже исследованным msETH/WETH. Дополнительно проверен
storage именно cvxCRV-пула по верифицированному layout:

- slot 1: factory `0xb9fc157394af804a3578134a6585c0dc9cc990d4`;
- slots 2/3: фактические CRV/cvxCRV, совпадают с публичными getters;
- slots 13/14: `rate_multipliers=[1e18,1e18]`.

В исходнике rates задаются только при защищённой от повторного вызова
инициализации. Ни вывод из одного названия токена, ни предположение о peg
для этой проверки не использовались.

## Запись в локальном реестре

Добавлена четвёртая запись в `stakeDAOEMARoutes` внутри `emaPriceRoutes.go`:

```text
token:             cvxCRV 0x62b9c7356a2dc64a1969e19c23e4f579f9810aa7
pool:              0x971add32ea87f10bd192671630be3be8a11b8623
anchor:            CRV 0xd533a949740bb3306d119cc777fa900ba034cd52
feed:              0xda0da298550e8e449b935cea865c8100f3ca1b73
targetIndex:       1
indexed:           false
anchorDescription: CRV / USD
```

Code hashes/implementation — выше. Общие проверки и вывод
`priceResolution.emaRoutes[]` уже предусмотрены существующим локальным кодом.
Тесты расширены на четыре записи: формула умножения, сохранение дисконта,
цена LP и hard deadlines. Curve/shared prices
и новая SQL-миграция для этого не требуются.

Поиск остаётся в пределах существующего времени/RPS. Непригодный EMA должен
оставлять цену недоступной, не запускать подстановку 1:1 или spot-курс.

## Ограничение воспроизводимости

Исторический eth_call на пользовательском блоке 26663496 был отклонён публичным
RPC: для archive-запроса требуется персональный token этого провайдера.
Ключ Alchemy пользователя не использовался. Чтения выше выполнены с `latest`,
не единым атомарным snapshot, поэтому цены/ликвидность — ориентировочные значения
исследования, а не перерасчёт пользовательского APR на прежнем блоке.
Финальную пользовательскую проверку можно выполнить подключённым маршрутом в diagnostics на
одном блоке, с имеющимися проверками header/hash и полным JSON причин отказа.

Источники:
[reference-пул](https://etherscan.io/address/0x971add32ea87f10bd192671630be3be8a11b8623#code),
[cvxCRV](https://etherscan.io/address/0x62b9c7356a2dc64a1969e19c23e4f579f9810aa7#code),
[CRV/USD](https://etherscan.io/address/0xda0da298550e8e449b935cea865c8100f3ca1b73#readContract).
