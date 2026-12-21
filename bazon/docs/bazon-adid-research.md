# Исследование: ID товара из Автозагрузки (ad_id) → product_id Bazon

Дата: 2026-12-21. Область: `chatbot/bridge/` и `chatbot/bazon/` (только Go stdlib,
без новых зависимостей; живые запросы к Bazon не выполнялись).

## Задача

Определить, можно ли документированным Bazon External API 2.0 преобразовать
ID из Автозагрузки, который приходит в чате, в `product_id` Bazon; извлечь
`autoload_id` из реальных payload-ов Bitrix/VibeCode; подготовить цепочку
`AdResolver` → `getProduct(with=chars)` → цена/остатки/`by_storages`/
`pictures_urls` → существующий конвейер фото; при неопределённом товаре не
готовить черновик, а показывать администратору причину
«товар по ID автозагрузки не определён».

## Источники и результаты проверки

- **`chatbot/bazon.txt`** — единственная доступная выгрузка Swagger UI (OAS3),
  8 655 строк, 45 методов. Поиск по словам `ad_id`, `avito`, `autoload`,
  `автозагрузк`, `old_id`, `id_pfx`, `export_config` не дал ни одного
  совпадения.
- `tag_for_export` встречается только в `Product.chars` (L940, L1113 и схема
  L6574) и не описан как ID Автозагрузки или параметр поиска.
- `oldbarcode` — поле карточки товара (L898, L1073, схема L6591), не
  документированный поиск по ID Автозагрузки.
- `getProducts` (L685) принимает `char_filters: array[object]` с полями
  `field`/`value`; `field` описан как `chars[].field_name` из
  `getCategoryChars`. Связь `tag_for_export`/`oldbarcode` с ID Автозагрузки в
  документации не описана. `search_by_part_number` ищет по номеру
  производителя (`mfrnumber`), а не по ID Автозагрузки.
- `getProduct` (L1040) принимает только `id*: int` и `with: string[]`
  (`chars`, `chars_full`); поиска по ad_id/autoload у метода нет.
- **Публичный `doc.json`** без токена вернул HTTP `401 Unauthorized`,
  тело `{"code":401,"message":"Missing credentials"}`. С токеном запрос не
  повторялся (требуется отдельное разрешение). Отдельного файла Swagger новее
  `bazon.txt` в рабочей папке и временном каталоге не найдено.

## Реальные payload-ы: откуда берётся autoload_id

В реальном логе `chatbot/panel/logs/bridge.log` (`step=event_debug`) метка
`ID товара из Автозагрузки:` находится в `data.chat.description`; в
нормализованном событии это `chat_description`. Примеры значений из логов:
числовые `517112973`, `475081238`, `521019233`, `526475814` и
алфавитно-цифровые `bz2085`, `bz91062`, `bz30726`, `bz60994`, `bz56931`.
Персональные данные из логов в документацию не переносились.

Реализация в `bridge/eventcontext.go`:

- `extractAutoloadID` извлекает **только числовое** значение после метки
  (регистр, пробелы и переводы строк допускаются); значения вида `bz…` и
  `123abc` игнорируются; при нескольких разных значениях метки результат
  считается неоднозначным и не заполняется.
- `extractRawChatContext` кладёт `autoload_id` в контекст события, только если
  метка реально присутствует в `chat.description`. Поле попадает в
  нормализованный `event_debug`, сессию диалога (`DialogView.autoload_id`) и
  уведомление администратору в тестовом режиме.

Ограничение: алфавитно-цифровые `bz…` намеренно не извлекаются, поэтому для
таких чатов `autoload_id` пуст и резолвер не вызывается. Если поддержка Bazon
подтвердит, что `bz…` — это тот же идентификатор Автозагрузки, правило
потребуется расширить отдельным решением.

## Вывод по документации

**Документированного способа получить `product_id` по ID из Автозагрузки в
Bazon External API 2.0 нет.** Поэтому:

- `bazon/autoload.go`: `AdResolver` с методом
  `ResolveProductID(ctx, autoloadID) (productID, found, err)`;
- `NewAdResolver("none")` (по умолчанию) всегда возвращает
  `(0, false, nil)` и не делает сетевых вызовов;
- `NewAdResolver("documented")` возвращает `ErrAdResolverNotDocumented`, пока
  документация не подтвердит поддерживаемый метод;
- неописанные `getAd` и внутренние web-UI запросы не реализованы и не
  вызываются; любой неизвестный метод отклоняется allowlist-ом до сети.

## Гипотезы (живьём не проверялись)

1. **`ad_id == product_id`** — не принимается как допущение. В логах уже есть
   расхождение: `160487` (ID Автозагрузки) и `162326` (ID товара Bazon).
2. **Поиск через `getProducts` с `char_filters`** по `tag_for_export` или
   `oldbarcode` — документально не подтверждён как поиск по ID Автозагрузки;
   возможная гипотеза для проверки только после согласия пользователя.
3. **`getProducts` с `search_by_part_number`** — ищет по `mfrnumber`; может
   быть проверено только на парах, где известен номер производителя, но это
   не документированный поиск по ID Автозагрузки.
4. **`getProduct(id=product_id)`** — читает карточку по уже известному ID, но
   не преобразует ad_id в product_id.
5. **Неописанные `getAd`/внутренние web-UI API** — запрещены условиями задачи.

## План живой проверки (только после явного «да»)

Для проверки нужны 3–5 пар «ID из Автозагрузки ↔ правильный ID товара Bazon»
от пользователя. Без пар выводы о соответствии не делаются. После «да»:

1. Только GET-запросы, только документированные методы, токен не логируется.
2. Для каждой пары — контрольный `GET /getProduct?id=<product_id>&with=chars`,
   чтобы убедиться в существовании карточки и зафиксировать её поля.
3. Проверить кандидатные документированные GET-запросы `getProducts`:
   `char_filters` с полем из `getCategoryChars` (например,
   `tag_for_export`/`oldbarcode`) и/или `search_by_part_number`, если он
   применим к паре.
4. Сохранить в отчёте метод, query и факт совпадения/несовпадения по каждой
   паре (без токенов и персональных данных).
5. Формулировка «ad_id найден» допускается только при наличии пар и
   подтверждающих query-ответов; иначе — запрос в поддержку по
   `bazon-adid-support-request.md`.

## Реализация в коде

- `bridge/eventcontext.go` — `extractAutoloadID`, `autoload_id` в
  `extractRequestContextFor`/`normalizedEventForLog`.
- `bridge/engine.go` — сохранение `autoload_id` в сессии, передача в
  `answerWithHintAutoload`, `handoffAdminWithoutDraft` (удержание без
  черновика и алерт с причиной), `DialogView.autoload_id`.
- `bridge/bridge.go` — передача `AutoloadID` в `bazon.Message`; при
  `NeedsAdmin` без текста ответа черновик не создаётся; `autoload_id` в
  контексте и тексте тестового уведомления администратору.
- `bazon/autoload.go` — `AdResolver`, `none`/`documented`, `handleAutoload`,
  `getProduct(with=chars)`, форматирование цены/остатков/`by_storages`,
  передача `pictures_urls` в существующий `collectPartPhotosChecked`.
- `bazon/service.go`, `bazon/parts.go` — поле `Message.AutoloadID`, поле
  `Service.adResolver`, `ByStorages` в `productInfo`.
- `bazon/policy.go`, `bazon/client.go` — allowlist-ы не расширялись; readonly
  по-прежнему запрещает все WRITE/WRITE_CRITICAL, `POST /batch` разрешён
  только для allowlisted GET-вызовов.
- `bazon/BOT_API.md` — добавлены раздел про ID Автозагрузки и карта
  кода↔документации.

## Тесты

- `bridge/autoload_test.go`: извлечение числового ID (регистр/пробелы/новые
  строки/несколько значений/`bz…`/мусор), контекст и `event_debug`, вывод в
  тестовом уведомлении, `none` → админ-причина без черновика и без сети,
  удержание диалога, разрешённый товар → `getProduct` → фото → отправка
  только в админ-чат тестового режима.
- `bazon/autoload_test.go`: режимы `NewAdResolver`, `none` без сети,
  ошибка резолвера, цепочка `getProduct(with=chars)` (цена, остатки,
  `by_storages`, `pictures_urls`, preview/all), ошибка `getProduct`,
  readonly-запреты `addProductPictures`/`setProducts`/`setContractor` и всех
  POST-записей, смешанный `POST /batch`, разрешённый GET-only `batch`,
  отклонение неизвестных `getAd`/`getAutoload`/`searchByAdID`.

## Что осталось непроверенным

- Живые вызовы Bazon (включая гипотезы по `ad_id`) — не выполнялись.
- `doc.json` с токеном — не запрашивался (нужно разрешение пользователя).
- Алфавитно-цифровые `bz…` — не извлекаются по условию «только числовой ID»;
  вопрос к поддержке Bazon включён в черновик запроса.
- Живая доставка в групповой чат VibeCode зависит от восстановления сети
  `vibecode.bitrix24.tech` и в этой задаче не проверялась.
