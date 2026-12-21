# BOT_API.md — что бот знает о Bazon External API 2.0

Источник: [`../bazon.txt`](../bazon.txt) (выгрузка Swagger UI, OAS3).
Здесь описаны только методы из жёстких allowlist-ов коннектора
(`chatbot/bazon/policy.go`) и только те сведения, которые есть в документации
или использует коннектор. Если сведений в `bazon.txt` нет, явно написано
**«в документации не описано»**. Остальные методы из `bazon.txt` в allowlist
не входят и в этом файле не перечислены.

`bazon.txt` — только документация для разработчиков; во время работы
программа его не читает. Сверка `BOT_API.md` с `bazon.txt` и allowlist-ами
выполняется тестом `TestBotAPIDocMatchesPolicyAndBazonDocs`.

## Хост, базовый URL и авторизация

- **Базовый URL (раздел `Servers`, `bazon.txt` L6 и L33):**
  `//triaparts.baz-on.ru/external-api/v2`. В коннекторе это
  `https://triaparts.baz-on.ru/external-api/v2` (константа `DefaultBaseURL`,
  переменная окружения `BAZON_BASE_URL`).
- **Схема:** в `bazon.txt` явно не указана; коннектор разрешает только
  `https`, хост строго `triaparts.baz-on.ru`, путь строго `/external-api/v2`,
  без порта, логина/пароля, query и fragment.
- **Токен:** только access token (AT) из `BAZON_TOKEN` (окружение/`.env`),
  никогда не логируется и не попадает в URL. Коннектор отправляет его заголовком
  `Authorization: Bearer <AT>`. В `bazon.txt` сказано только «Требуется
  Bearer-токен» (L1616) и «Токен не передан или недействителен» (401);
  точное имя заголовка и схема передачи в `bazon.txt` — **в документации не
  описано**. Refresh token (RT) и endpoints выдачи/обновления/отзыва токена в
  `bazon.txt` — **в документации не описано**.
- **Формат вызовов:** READ-методы — `GET /<method>` с параметрами в query
  string (скаляры `key=value`, массивы скаляров повторяющимися ключами,
  массивы объектов — `char_filters[0][field]=...`); POST-методы — JSON-тело
  (`application/json`), кроме `addProductPictures` (`multipart/form-data`).
  `batch` — `POST /batch` с JSON-телом.
- **Формат ошибок:** `{"code":<int>,"message":"..."}` (например, 401) или
  `{"error":{"code":"...","message":"...","details":{...}}}` (413, 422 и
  ошибки валидации). В `batch` ошибка отдельного вызова возвращается на его
  месте, например `{"error":"VALIDATION_FAILED"}`, и не прерывает остальные
  вызовы. Точные тексты и полный перечень кодов ошибок для каждого метода —
  в `bazon.txt`; ниже перечислены документированные HTTP-коды.

## ID товара из Автозагрузки (ad_id / autoload_id)

- В реальных событиях Bitrix24/VibeCode метка `ID товара из Автозагрузки:`
  встречается в `data.chat.description` (нормализованное поле
  `chat_description`). Мост (`bridge/eventcontext.go`, `extractAutoloadID` и
  `extractRawChatContext`) извлекает из неё только числовой ID (например,
  `517112973`) и сохраняет его как `autoload_id` в контексте события, сессии
  диалога и уведомлении администратору. Алфавитно-цифровые значения вида
  `bz2085` не извлекаются; при нескольких разных значениях поле не
  заполняется.
- **Поиск товара по ID из Автозагрузки в Bazon External API 2.0 — в
  документации не описано.** В `bazon.txt` нет ни одного упоминания `ad_id`,
  `avito`, `autoload`, `автозагрузк`, `old_id`, `id_pfx`, `export_config`;
  нет метода или параметра, который по ID из Автозагрузки возвращает
  `product_id`. `Product.chars.tag_for_export` (L940, L1113, схема L6574) и
  `oldbarcode` — это поля карточки, а не документированный поиск по ID
  Автозагрузки. `getProducts` принимает `char_filters` с `field` из
  `getCategoryChars`, но привязка `tag_for_export`/`oldbarcode` к ID
  Автозагрузки в документации не описана.
- Публичный `doc.json` без токена вернул HTTP 401 `Missing credentials`; с
  токеном не запрашивался. Отдельного файла Swagger новее `bazon.txt` в
  рабочей папке нет.
- Код: `bazon/autoload.go` — интерфейс `AdResolver`
  (`ResolveProductID(ctx, autoloadID) (productID, found, err)`).
  `NewAdResolver("none")` (режим по умолчанию) возвращает «не определён» и не
  делает сетевых вызовов; `NewAdResolver("documented")` отклоняется ошибкой
  `ErrAdResolverNotDocumented`, пока документация не подтверждает метод.
  Неописанные `getAd`/внутренние web-UI запросы не используются: неизвестный
  метод отклоняется в `policy.go`/`client.go` до сети.
- Если товар по ID не определён (режим `none`, ошибка резолвера или
  `getProduct` не вернул карточку), `Service.Handle` возвращает
  `Outcome{Handled:true, Method:"ad_resolver"|"getProduct", NeedsAdmin:true,
  AdminReason:"товар по ID автозагрузки не определён"}` без текста ответа;
  мост не готовит черновик автоматически и показывает администратору причину
  «товар по ID автозагрузки не определён».
- Если резолвер вернул `product_id`, используется только документированный
  `GET /getProduct` (`id*: int`, `with: string[]` = `chars`, `bazon.txt`
  L1040): из ответа `{"product": ProductCard}` берутся `name`,
  `chars.condition`/`used`, `price`, `amount`, `reserved`, `by_storages`
  (`storage_id`, `amount`, `reserved`), `in_storages`, `pictures_urls`; фото
  передаются в существующий конвейер `collectPartPhotosChecked` →
  `Outcome.Photos` (мост скачивает и загружает их сам). Живые проверки гипотез
  не выполнялись: нужны явное согласие пользователя и 3–5 пар «ID
  Автозагрузки ↔ товар Bazon» (только GET).
- Исследование и черновик запроса в поддержку:
  [`docs/bazon-adid-research.md`](docs/bazon-adid-research.md),
  [`docs/bazon-adid-support-request.md`](docs/bazon-adid-support-request.md).

## Карта кода коннектора и документации

| Код | Что делает | Документация |
| --- | --- | --- |
| `config.go` | `LoadConfigFrom`: `BAZON_TOKEN`, `BAZON_BASE_URL`, `BAZON_MODE`, `BAZON_WRITE_CHATS`, `BAZON_CRITICAL_ENABLED`, `BAZON_CONTEXT_RECORDS`; токен не логируется | `bazon.txt` Servers L6/L33, L1616; ответ 401 |
| `policy.go` | Жёсткие allowlist-ы READ/WRITE/WRITE_CRITICAL, `LevelOf`, `BatchMethods` (только READ, 1–100, без вложенного `batch` и POST-глаголов) | Разделы и endpoint-ы `bazon.txt`; `batch` L4585 |
| `client.go` | `Read` → GET с query; `Call` → POST JSON/`multipart/form-data`/`batch`; проверка allowlist и write-gates до сети; ошибки и backoff только для чтения | Формат вызовов и ошибок выше; `addProductPictures` L1558, `batch` L4585 |
| `intents.go` | `detectWriteIntent` / `detectReadIntent`: фразы → документированные методы и параметры; `ExplicitWriteRequest` | Разделы методов ниже |
| `service.go` | `Service.Handle`: подтверждения, write-gates, autoload, подбор деталей, READ-контекст; подтверждение кода — локальная логика коннектора, не API | Разделы методов ниже; `setProducts` L1678, критические методы L2658–L6251 |
| `parts.go` | `getPartnames`, `getCarsrc`, `getCarsrcs`, `getProducts` (подбор деталей/доноров/фото); `Product`/`ProductCard` поля | L189, L430, L295, L685; схема `Product` L896–L1025 |
| `autoload.go` | `AdResolver`, `NewAdResolver`, `handleAutoload`: `getProduct` с `with=chars` для разрешённого товара; при неопределённом товаре — `NeedsAdmin` без черновика | L1040; поиск по ID Автозагрузки — **в документации не описано** |
| `photos.go` | `collectPartPhotosChecked` и проверка `pictures_urls`; скачивание фото с локальным allowlist хостов | `pictures_urls` L916–919, L1089–1092; формат URL — **в документации не описано** |
| `context.go` | `FormatContext`: сжатие документированных конвертов и полей для `/chat`, маскирование PII | Ответы 200 методов в `bazon.txt` |
| `BOT_API.md` / `../bazon.txt` | Карта используемых методов и полей / исходная выгрузка Swagger UI (OAS3) | — |

## Фото товаров и доноров (photo-link fields)

Поля ссылок на фото документированы в карточках:

- `getCarsrcs` / `getCarsrc` (модель `CarSrc`, примеры L376–380, L477–481,
  схема L7082–7083): `pictures_urls: [string]`,
  `pictures_thumbs_urls: [string]`, `video: string` (ссылка на видео).
- `getProducts` / `getProduct` (модели `Product` / `ProductCard`, примеры
  L916–919, L1089–1092, схема L6621–6624, L6663–6666):
  `pictures_urls: [string]`, `video_url: string($uri), nullable` (полный URL
  видео).
- `addProductPictures` возвращает
  `{"product_id": int, "pictures": [{"picture_id": int, "url": string}]}`;
  документация говорит, что `url` совпадают с `getProduct` (L1581, L1586–1592).

В примерах `pictures_urls` и `pictures_thumbs_urls` показаны только как
массивы строк `"string"`: **схема, домен/хост, пути и параметры этих URL —
в документации не описано**. Необходимость авторизации для скачивания файлов
по этим URL — **в документации не описано**. Коннектор не угадывает хост и
принимает только явно настроенный allowlist хостов фото.

---

## Справочники

### GET /getStorages

- Раздел: `Справочники`, `bazon.txt` L39.
- Параметры (query): `limit: int`, `offset: int`, `ids: int[]`.
- Ответ 200: `{"storages":[{"id": int, "name": string, "is_hidden": bool, "is_income_point": bool, "is_issue_point": bool}]}`.
- Ошибки: 401 (токен не передан/недействителен), 413 (тело > 5 МиБ), 422 (параметры запроса).

### GET /getPaysources

- Раздел: `Справочники`, `bazon.txt` L111.
- Параметры (query): `limit: int`, `offset: int`, `ids: int[]`, `is_archive: bool` (true — только архивные, false — только действующие; по умолчанию архивные скрыты).
- Ответ 200: `{"paysources":[{"id": int, "name": string, "type": string, "is_archive": bool}]}`.
- Ошибки: 401, 413, 422.

### GET /getPartnames

- Раздел: `Справочники`, `bazon.txt` L189.
- Параметры (query): `order: string` (`asc`/`desc`, сортировка по id), `limit: int`, `offset: int`, `ids: int[]`, `min_id: int`, `max_id: int`, `min_created_at: string`, `max_created_at: string` (время UTC до секунд, без `Z` и смещения).
- Ответ 200: `{"offset": int, "limit": int, "found": int, "partnames":[{"id": int, "created_at": string, "name": string, "ethalon_name": string, "ethalon_category": string}]}`.
- Ошибки: 401, 413, 422.

### GET /getCarsrcs

- Раздел: `Справочники`, `bazon.txt` L295.
- Параметры (query): `order: string` (`asc`/`desc`, по id), `limit: int`, `offset: int`, `ids: int[]`, `min_id: int`, `max_id: int`, `min_created_at: string`, `max_created_at: string`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "carsrcs":[CarSrc]}`; `CarSrc` содержит `id`, `created_at`, `number`, `mark`, `model`, `body`, `motor`, `year`, `steerwheel`, `geartype`, `drivetype`, `gearbox`, `complection`, `vin`, `description`, `note`, `mileage`, `color`, `cost`, `video`, `pictures_urls`, `pictures_thumbs_urls`, `status`, `status_code`, `shipment`, `shipment_id`, `generation_id`, `gen_version_id`, `generation_name`, `gen_version_name` (см. также раздел «Фото»).
- Ошибки: 401, 413, 422.

### GET /getCarsrc

- Раздел: `Справочники`, `bazon.txt` L430.
- Параметры (query): `id: int` (id донора, взаимоисключим с `number`), `number: string` (номер донора, точное совпадение, взаимоисключим с `id`).
- Ответ 200: `{"carsrc": CarSrc}` (карточка автомобиля-донора, поля `CarSrc` см. в `getCarsrcs` и разделе «Фото»).
- Ошибки: 401, 404 (донор не найден), 413, 422 (найдено несколько доноров с таким номером — передайте `id` вместо `number`).

### GET /getCategoryChars

- Раздел: `Справочники`, `bazon.txt` L542.
- Параметры (query): `category_id*: int` (обязателен: 1 — запчасти, 2 — колёса, 3 — услуги).
- Ответ 200: `{"chars":[...]}` — характеристики категории для `incomeCreateProduct` и `setProducts`: `field_name`, `value_kind` (формат значения), `values` (варианты при `value_kind=values`).
- Ошибки: 401, 413, 422 (`category_id` обязателен и должен быть 1, 2 или 3).

### GET /getUsers

- Раздел: `Справочники`, `bazon.txt` L614.
- Параметры: нет (`No parameters`).
- Ответ 200: `{"users":[{"id": int, "name": string, "nickname": string, "fio": string, "phone": string, "email": string, "is_banned": bool}]}`.
- Ошибки: 401, 413, 422.

## Товары

### GET /getProducts

- Раздел: `Товары`, `bazon.txt` L685.
- Параметры (query): `order_by: string` (`id`/`created_at`/`updated_at`/`price`), `partname_id: int`, `search_by_part_number: string`, `category_id: int` (1 — запчасти), `char_filters: array[object]` (`field`, `value`), `carsrc_number: string`, `storage_ids: int[]`, `in_stock_filter: string` (`all`/`available`/`in_stock`), `with_moving_to_storages: bool`, `min_price: number`, `max_price: number`, `min_updated_at: string`, `max_updated_at: string`, `income_number: string`, `sale_number: string`, `return_number: string`, `moving_number: string`, `writeoff_number: string`, `stocktaking_number: string`, `only_archived: bool`, `with: string[]` (`chars`, `chars_full`), `order: string` (`asc`/`desc`), `limit: int`, `offset: int`, `ids: int[]`, `min_id: int`, `max_id: int`, `min_created_at: string`, `max_created_at: string`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "products":[Product]}`. Документированные поля `Product`: `id`, `created_at`, `name`, `type`, `used`, `oldbarcode`, `price`, `install_price`, `drom_discount_value`, `amount`, `reserved`, `last_rack`, `in_storages`, `in_movings_to`, `by_storages` (`storage_id`, `amount`, `reserved`, `moving_amount`, `moving_reserved`), `pictures_urls: [string]`, `video_url: string($uri), nullable`, `chars` (`condition`, `comment`, `note`, `note2`, `note3`, `comment_for_advert`, `title_for_advert`, `dimensions`, `weight`, `package_dimensions`, `package_weight`, `tnved`, `okpd2`, `origin_country`, `compliance_*`, `tag_for_export`, `chars_part`, `chars_wheel`). `chars_part`: `partname_id`, `partname_name`, `carsrc`, `carsrc_mark`, `carsrc_model`, `carsrc_body`, `carsrc_motor`, `carsrc_year`, `carsrc_complection`, `front_back`, `left_right`, `color`, `marking`, `manufacturer`, `mfrnumber`, `crossnumbers`; `chars_wheel`: `wheel_part`, `wheel_set_number`, `wheel_disk_diameter`, `tire_*`, `disk_*`.
- Ошибки: 401, 404 (документ по номеру не найден), 413, 422.

### GET /getProduct

- Раздел: `Товары`, `bazon.txt` L1040.
- Параметры (query): `id*: int` (обязателен), `with: string[]` (`chars` — общие характеристики, `chars_full` — дополнительно `chars_part` и `chars_wheel`).
- Ответ 200: `{"product": ProductCard}` — карточка товара, включая проданные и архивные товары; поля как у `Product` в `getProducts` (`pictures_urls`, `video_url`, `chars` и т. д.).
- Ошибки: 401, 404 (товар не найден), 413, 422.

### GET /getProductPriceLog

- Раздел: `Товары`, `bazon.txt` L1367.
- Параметры (query): `id*: int` (обязателен), `min_updated_at: string`, `max_updated_at: string`, `limit: int`, `offset: int`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "log":[{"id": int, "product_id": int, "user_id": int, "old_price": number, "new_price": number, "source": string, "created_at": string}]}` — история изменения розничной цены товара.
- Ошибки: 401, 413, 422.

### GET /getProductFieldLog

- Раздел: `Товары`, `bazon.txt` L1459.
- Параметры (query): `field: string`, `id*: int` (обязателен), `min_updated_at: string`, `max_updated_at: string`, `limit: int`, `offset: int`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "log":[{"id": int, "product_id": int, "user_id": int, "field": string, "old_value": string, "new_value": string, "source": string, "created_at": string}]}` — изменения полей товара (кроме цены и применимости).
- Ошибки: 401, 413, 422.

### POST /addProductPictures

- Раздел: `Товары`, `bazon.txt` L1558.
- Параметры: `No parameters`.
- Тело запроса (`multipart/form-data`): `product_id*: int` (идентификатор товара), `photos[]*: array[file]` — от 1 до 30 файлов JPEG, до 300 КиБ каждый, до 800 пикселей по большей стороне.
- Ответ 200: `{"product_id": int, "pictures":[{"picture_id": int, "url": string}]}` — добавленные фотографии в порядке передачи; URL совпадают с `getProduct`.
- Ошибки: 400 (хотя бы один файл не прошёл проверку — не добавляется ни одной фотографии; возможные коды: `PHOTOS_REQUIRED`, `TOO_MANY_PHOTOS`, `PHOTO_TOO_LARGE`, `INVALID_PHOTO`, `PHOTO_DIMENSIONS_EXCEEDED`, `PRODUCT_PHOTO_LIMIT_EXCEEDED`), 401 (требуется Bearer-токен), 403 (недостаточно прав или загрузка заблокирована биллингом), 404 (товар не найден в текущей компании), 413, 422 (некорректный `product_id` или неизвестное поле).

### POST /setProducts

- Раздел: `Товары`, `bazon.txt` L1678.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `ids: [int]`, `dry_run: bool`, `fields: [{"field": string, "action": string, "value": any}]` (пример документации: `partname_id`, `lr`, `mfrnumber`, `carsrc`, `price`; `action: "set"`).
- Ответ 200: `{"matched_count": int, "updated_count": int}` — `matched_count`: товары из `ids`, не в архиве; `updated_count`: изменённые (0 при `dry_run=true`).
- Ошибки: 401, 403 (недостаточно прав для выбранных полей: характеристики/цена), 413, 422 (параметры и значения полей; ошибки отдельных полей могут быть в `error.details.error_fields`).

## Контрагенты

### GET /getContractors

- Раздел: `Контрагенты`, `bazon.txt` L1785.
- Параметры (query): `name: string`, `phone: string`, `email: string`, `manager_comment: string`, `order: string`, `limit: int`, `offset: int`, `ids: int[]`, `min_id: int`, `max_id: int`, `min_created_at: string`, `max_created_at: string`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "contractors":[Contractor]}` (поля контрагента см. в теле `setContractor`).
- Ошибки: 401, 413, 422.

### POST /setContractor

- Раздел: `Контрагенты`, `bazon.txt` L1917.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `name: string`, `type: "person"`, `id: int`, `phone: string`, `email: string`, `manager_comment: string`, `legal_data: {name, legal_address, real_address, inn, kpp, bank_name, bik, checking_account, correspondent_account, phone}`, `print_comment: string`. Обязательность отдельных полей в примере не размечена — **в документации не описано**.
- Ответ 200: `{"contractor": Contractor}` — сохранённый контрагент.
- Ошибки: 401, 413, 422 (не удалось сохранить: формат телефона/почты, номер принадлежит другому контрагенту, системного контрагента редактировать нельзя).

## Документы

### GET /getIncomes

- Раздел: `Документы`, `bazon.txt` L2007.
- Параметры (query): `min_sum: number`, `max_sum: number`, `order_by: string` (`id`/`created_at`/`updated_at`/`number`/`sum`/`state`), `numbers: string[]`, `states: string[]`, `min_updated_at: string`, `max_updated_at: string`, `manager_id: int`, `with: string[]` (`items`, `files`, `lock_flag`, `cost`), `order: string` (`asc`/`desc`), `limit: int`, `offset: int`, `ids: int[]`, `min_id: int`, `max_id: int`, `min_created_at: string`, `max_created_at: string`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "documents":[Income]}`.
- Ошибки: 401, 403 (для `with=cost`, `min_sum`, `max_sum`, `order_by=sum` нужно право просмотра себестоимости), 413, 422.

### POST /incomeCreate

- Раздел: `Документы`, `bazon.txt` L2226.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `storage_id: int`, `comment: string` (до 1000 символов).
- Ответ 200: `{"document": Income}` — созданный черновик поступления.
- Ошибки: 401, 409 (в режиме ручного учёта остатков поступления создавать нельзя), 413, 422 (несуществующий `storage_id`, длина `comment`).

### POST /incomeCreateProduct

- Раздел: `Документы`, `bazon.txt` L2351.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`, `type: "part"`, `price: number`, `cost: number`, `amount: int`, `force_similar: bool`, `fields: [{"field": string, "value": any}]` (пример: `partname_id`, `lr`, `mfrnumber`, `carsrc`).
- Ответ 200: `{"product_id": int, "document_item_id": int, "document": Income}` — товар создан и добавлен в поступление.
- Ошибки: 401, 404 (поступление не найдено), 409 (нужен черновик; ручной учёт; найдены похожие запчасти — их id в `error.details.product_ids`, для создания всё равно передайте `force_similar=true`), 413, 422 (только `type=part`; `amount` — целое от 1; для количества > 1 укажите в `fields` характеристику `used=new`).

### POST /incomeAddItems

- Раздел: `Документы`, `bazon.txt` L2512.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`, `items: [{"product_id": int, "amount": int, "cost": number}]`.
- Ответ 200: `{"document": Income, "item_ids": [int]}` — товары добавлены.
- Ошибки: 401, 404 (поступление не найдено), 409 (только черновик; до 600 позиций; каждый товар б/у отдельной позицией с `amount=1`), 413, 422 (параметры позиций; `product_id` должен указывать на существующий складской товар).

### POST /incomeComplete

- Раздел: `Документы`, `bazon.txt` L2658.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`.
- Ответ 200: `{"document": Income}` — поступление проведено.
- Ошибки: 401, 404 (поступление не найдено), 409 (только черновик с указанным складом), 413.

### POST /incomeRevert

- Раздел: `Документы`, `bazon.txt` L2782.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`.
- Ответ 200: `{"document": Income}` — проводка отменена, документ снова черновик.
- Ошибки: 401, 403 (недостаточно прав), 404 (поступление не найдено), 409 (не проведено, заблокировано или проводку нельзя отменить для отдельных товаров; их id могут быть в `error.details.problem_product_ids`), 413.

### POST /incomeEditData

- Раздел: `Документы`, `bazon.txt` L2918.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`, `shipment_id: int`, `storage_id: int`, `comment: string`.
- Ответ 200: `{"document": Income}` — данные поступления изменены.
- Ошибки: 401, 403 (недостаточно прав), 404 (поступление не найдено), 409 (`storage_id` можно изменить только у черновика), 413, 422 (значения `shipment_id`/`storage_id`/`comment`; нужно изменить хотя бы одно поле; `comment` до 1000 символов).

### GET /getSales

- Раздел: `Документы`, `bazon.txt` L3069.
- Параметры (query): `contractor_ids: int[]`, `storage_id: int`, `min_sum: number`, `max_sum: number`, `delivery_comment: string`, `source: string`, `order_by: string` (`id`/`created_at`/`updated_at`/`number`/`sum`/`state`), `numbers: string[]`, `states: string[]` (`draft`, `reserve`, `readytoissue`, `packed`, `goingtotc`, `issued`, `issuedtotc`, `complete`, `canceled`), `min_updated_at: string`, `max_updated_at: string`, `manager_id: int`, `with: string[]` (`items`, `files`, `lock_flag`, `cost`), `order: string` (`asc`/`desc`), `limit: int`, `offset: int`, `ids: int[]`, `min_id: int`, `max_id: int`, `min_created_at: string`, `max_created_at: string`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "documents":[Sale]}`.
- Ошибки: 401, 403 (для `with=cost` нужно право просмотра себестоимости), 413, 422.

### GET /getSalesItems

- Раздел: `Документы`, `bazon.txt` L3315.
- Параметры (query): `order: string` (`asc`/`desc`), `limit: int`, `offset: int`, `document_ids: int[]`, `with_removed_items: bool` (по умолчанию false), `min_created_at: string`, `max_created_at: string`, `min_updated_at: string`, `max_updated_at: string`, `with: string[]` (`cost`), `states: string[]`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "items":[DocumentItem]}` — позиции сделок единым списком; номер сделки — в `document_number` каждой позиции.
- Ошибки: 401, 403 (для `with=cost` нужно право просмотра себестоимости), 413, 422.

### GET /isDocumentLocked

- Раздел: `Документы`, `bazon.txt` L3467.
- Параметры (query): `document_id*: int` (обязателен).
- Ответ 200: `{"document_id": int, "locked": bool}`.
- Ошибки: 401, 404 (документ не найден), 413, 422.

### GET /getReturns

- Раздел: `Документы`, `bazon.txt` L3539.
- Параметры (query): `storage_id: int`, `min_sum: number`, `max_sum: number`, `order_by: string` (`id`/`created_at`/`updated_at`/`number`/`sum`/`state`), `numbers: string[]`, `states: string[]`, `min_updated_at: string`, `max_updated_at: string`, `manager_id: int`, `with: string[]` (`items`, `files`, `lock_flag`, `cost`), `order: string` (`asc`/`desc`), `limit: int`, `offset: int`, `ids: int[]`, `min_id: int`, `max_id: int`, `min_created_at: string`, `max_created_at: string`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "documents":[Return]}`.
- Ошибки: 401, 403 (для `with=cost` нужно право просмотра себестоимости), 413, 422.

### GET /getWriteoffs

- Раздел: `Документы`, `bazon.txt` L3764.
- Параметры (query): `storage_id: int`, `min_sum: number`, `max_sum: number`, `order_by: string` (`id`/`created_at`/`updated_at`/`number`/`sum`/`state`), `numbers: string[]`, `states: string[]`, `min_updated_at: string`, `max_updated_at: string`, `manager_id: int`, `with: string[]` (`items`, `files`, `lock_flag`, `cost`), `order: string` (`asc`/`desc`), `limit: int`, `offset: int`, `ids: int[]`, `min_id: int`, `max_id: int`, `min_created_at: string`, `max_created_at: string`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "documents":[Writeoff]}`.
- Ошибки: 401, 403 (для `with=cost` нужно право просмотра себестоимости), 413, 422.

### GET /getMovings

- Раздел: `Документы`, `bazon.txt` L3989.
- Параметры (query): `storage_id: int`, `aim_storage_id: int`, `min_sum: number`, `max_sum: number`, `order_by: string` (`id`/`created_at`/`updated_at`/`number`/`sum`/`state`), `numbers: string[]`, `states: string[]`, `min_updated_at: string`, `max_updated_at: string`, `manager_id: int`, `with: string[]` (`items`, `files`, `lock_flag`, `cost`), `order: string` (`asc`/`desc`), `limit: int`, `offset: int`, `ids: int[]`, `min_id: int`, `max_id: int`, `min_created_at: string`, `max_created_at: string`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "documents":[Moving]}`.
- Ошибки: 401, 403 (для `with=cost` нужно право просмотра себестоимости), 413, 422.

### GET /getDocumentPaidSources

- Раздел: `Документы`, `bazon.txt` L4220.
- Параметры (query): `document_id*: int` (обязателен).
- Ответ 200: `{"document_id": int, "paid_sources":[...]}` — оплаты документа в разрезе источников платежа для сделки и её возвратов; при оплате с баланса `paysource_id` и `paysource_name` равны `null`.
- Ошибки: 401, 404 (документ не найден), 413, 422 (нужен `document_id` сделки или возврата).

## Платежи

### GET /getOrders

- Раздел: `Платежи`, `bazon.txt` L4300.
- Параметры: **в документации не описано**.
- Ответ 200: **в документации не описано**.
- Ошибки: **в документации не описано**.

## Чеки

### GET /getReceipts

- Раздел: `Чеки`, `bazon.txt` L4307.
- Параметры (query): `for_sale_document: string` (номер сделки, для которой ищутся связанные записи, включая её возвраты), `order: string` (`asc`/`desc`), `limit: int`, `offset: int`, `ids: int[]`, `min_id: int`, `max_id: int`, `min_created_at: string`, `max_created_at: string`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "receipts":[Receipt]}`; `Receipt` содержит `id`, `created_at`, `created_by`, `updated_at`, `updated_by`, `sum`, `sum_electron`, `sum_cash`, `tax_system`, `state`, `operation_type`, `payment_type`, `cashmachine_number`, `order_id`, `contractor_id`, `document_id`, `document_type`, `document_number`, `customer_contact`, `cashier_string`.
- Ошибки: 401, 413, 422.

### GET /getReceipt

- Раздел: `Чеки`, `bazon.txt` L4434.
- Параметры (query): `id*: int` (обязателен, id чека).
- Ответ 200: `{"receipt": Receipt}`.
- Ошибки: 401, 404 (чек не найден), 413, 422.

## Служебные

### GET /getCompanySettings

- Раздел: `Служебные`, `bazon.txt` L4526.
- Параметры: нет (`No parameters`).
- Ответ 200: `{"company":{"id": int, "name": string, "host": string, "timezone_name": string, "timezone_offset_seconds": int}}`.
- Ошибки: 401, 413, 422.

### POST /batch

- Раздел: `Служебные`, `bazon.txt` L4585.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `{"request":[{"method":"getProducts","params":{...}}, ...]}` — от 1 до 100 GET-вызовов; в коннекторе разрешены только READ-методы, без вложенного `batch`.
- Ответ 200: `{"response":[...]}` — результаты в порядке `request`; ошибка отдельного вызова приходит на его месте, например `{"error":"VALIDATION_FAILED"}`, и не прерывает пакет.
- Ошибки: 401, 413, 422 (в `request` передайте от 1 до 100 вызовов, для каждого укажите `method`).

## Аналитика и аудит

### GET /getOperations

- Раздел: `Аналитика и аудит`, `bazon.txt` L4663.
- Параметры (query): `document_id: int` (id базового документа), `document_number: string`, `document_type: string`, `min_created_at: string`, `max_created_at: string`, `limit: int`, `offset: int`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "operations":[{"id": int, "name": string, "document_id": int, "document_type": string, "user_id": int, "created_at": string}]}`.
- Ошибки: 401, 413, 422.

### GET /getInventoryChanges

- Раздел: `Аналитика и аудит`, `bazon.txt` L4769.
- Параметры (query): `min_created_at: string`, `max_created_at: string`, `product_id: int`, `storage_id: int`, `created_by: int`, `limit: int`, `offset: int`.
- Ответ 200: `{"offset": int, "limit": int, "found": int, "changes":[{"id": int, "created_at": string, "created_by": int, "product_id": int, "storage_id": int, "aim_storage_id": int, "amount": number, "cost": number, "income_item_id": int, "income_cost": number, "income_over_cost": number, "document_id": int, "document_number": string, "document_type": string, "document_item_id": int, "base_document_id": int, "base_document_number": string, "base_document_type": string, "moving_id": int, "moving_number": string, "moving_item_id": int, "operation_id": string, "operation_type": string}]}`.
- Ошибки: 401, 413, 422.

## Сделки (операции)

### POST /saleCreate

- Раздел: `Сделки (операции)`, `bazon.txt` L4891.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `contractor_id: int`, `storage_id: int`, `manager_id: int`, `sale_source_id: int`, `delivery_comment: string`, `comment: string`, `source: string`, `source_id: string`, `source_data: object`, `reserve: bool`, `items: [{"product_id": int, "amount": number, "cost": number, "storage_id": int}]`.
- Ответ 200: `{"document": Sale, "items_errors": [...], "reservation": ...}` — сделка создана.
- Ошибки: 401, 403 (для цены позиции, отличной от розничной, нужно право на скидку), 409 (недопустимый склад/источник, больше 200 позиций либо недостаточно товара при `reserve=true`; ручной учёт), 413, 422 (некорректные параметры или отклонены все позиции; причины в `error.details.items`).

### POST /saleEditItemCost

- Раздел: `Сделки (операции)`, `bazon.txt` L5419.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`, `item_id: int`, `cost: number`.
- Ответ 200: `{"document": Sale, "items_errors": [...], "reservation": ...}` — цена позиции изменена.
- Ошибки: 401, 403 (нужно право на скидку), 404 (сделка не найдена), 409 (состояние сделки/позиции не допускает изменение; ручной учёт), 413, 422 (цена и `item_id`; позиция должна принадлежать сделке `document_id`).

### POST /saleEditItemAmount

- Раздел: `Сделки (операции)`, `bazon.txt` L5556.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`, `item_id: int`, `amount: int`.
- Ответ 200: `{"document": Sale, "items_errors": [...], "reservation": ...}` — количество позиции изменено.
- Ошибки: 401, 404 (сделка не найдена), 409 (состояние не допускает изменение или не хватает товара для увеличения резерва; сведения в `error.details.items`; ручной учёт), 413, 422 (положительное целое `amount` и `item_id` позиции из сделки `document_id`).

### POST /salePay

- Раздел: `Сделки (операции)`, `bazon.txt` L5805.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`, `paid: number`, `paysource_id: int`, `sum: number`, `sum_by_paysources: [{"paysource_id": int, "sum": number}]`, `pay_from_balance: bool`, `paysource_payment_id: string`, `paysource_info: object`, `comment: string`.
- Ответ 200: `{"orders": [...], "document": Sale, "items_errors": [...], "reservation": ...}` — оплата принята; `orders` содержит все приходные ордера сделки.
- Ошибки: 401, 403 (недостаточно прав), 404 (сделка не найдена), 409 (оплата доступна в статусе `reserve`; проверьте источник, остаток и средства; повторный `paysource_payment_id` у того же источника недопустим; ручной учёт; при несовпадении `paid` — `SALE_PAID_MISMATCH`), 413, 422 (передайте один из `paysource_id`, `pay_from_balance`, `sum_by_paysources`).

### POST /saleRefund

- Раздел: `Сделки (операции)`, `bazon.txt` L5971.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`, `paid: number`, `sum: number`, `sum_by_paysources: [{"paysource_id": int, "sum": number}]`, `pay_to_balance: bool`, `paysource_info: object`.
- Ответ 200: `{"document": Sale, "items_errors": [...], "reservation": ...}` — оплата возвращена.
- Ошибки: 401, 403 (недостаточно прав), 404 (сделка не найдена), 409 (статус не допускает возврат, сумма превышает оплаченную или источник недоступен; ручной учёт; при несовпадении `paid` — `SALE_PAID_MISMATCH`), 413, 422 (выберите один способ: `pay_to_balance=true` или `sum_by_paysources`; сумма по источникам должна совпадать с `sum`).

### POST /saleIssue

- Раздел: `Сделки (операции)`, `bazon.txt` L6116.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`.
- Ответ 200: `{"document": Sale, "items_errors": [...], "reservation": ...}` — сделка выдана.
- Ошибки: 401, 403 (недостаточно прав), 404 (сделка не найдена), 409 (нужна полная оплата; статус сделки и позиций должны допускать выдачу; ручной учёт), 413, 422 (положительный целый `document_id`).

### POST /saleCancel

- Раздел: `Сделки (операции)`, `bazon.txt` L6251.
- Параметры: `No parameters`.
- Тело запроса (`application/json`): `document_id: int`.
- Ответ 200: `{"document": Sale, "items_errors": [...], "reservation": ...}` — сделка отменена.
- Ошибки: 401, 404 (сделка не найдена), 409 (статус сделки или позиций не допускает отмену либо осталась невозвращённая оплата, в том числе по чекам; причины в `error.details.current_state` или `error.details.paid`; ручной учёт), 413, 422 (положительный целый `document_id`).
