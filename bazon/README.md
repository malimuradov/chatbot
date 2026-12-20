# Bazon External API 2.0 — коннектор

Отдельный Go-модуль `chatbot/bazon` (только стандартная библиотека, Go 1.22).
Его импортирует мост `chatbot/bridge` через `replace chatbot/bazon => ../bazon`.
Реальных обращений к Bazon в тестах нет: все проверки идут через `httptest` и
`bazon.NewClientForTest` (только loopback).

Формат запросов и ответов сверен с документацией API в
[`../bazon.txt`](../bazon.txt) (выгрузка Swagger UI, OAS3). Живые вызовы на
реальном портале ещё не выполнялись: первый запуск — только в режиме
`readonly` и только безопасный метод `getCompanySettings`.
Краткая карта только используемых ботом методов и полей:
[`BOT_API.md`](BOT_API.md).

## Настройки (окружение)

| Переменная | По умолчанию | Назначение |
| --- | --- | --- |
| `BAZON_TOKEN` | — | Токен; без него коннектор выключен. Никогда не логируется и не коммитится |
| `BAZON_BASE_URL` | — | `https://triaparts.baz-on.ru/external-api/v2` (раздел `Servers` в `bazon.txt`). Обязателен при заданном `BAZON_TOKEN`; другой хост/схема/путь отклоняются, без него мост не стартует |
| `BAZON_MODE` | `readonly` | `readonly` — все записи запрещены; `readwrite` — разрешает запись при остальных условиях |
| `BAZON_WRITE_CHATS` | — | Список `dialogId` через запятую, где разрешена запись |
| `BAZON_CRITICAL_ENABLED` | `false` | Разрешение критических операций (всё равно требуется код) |
| `BAZON_CONTEXT_RECORDS` | `5` | Сколько записей отдавать chatbot в контексте (1–20) |

Клиент `bazon.NewClient` принимает только документированный
`https://triaparts.baz-on.ru/external-api/v2` из `BAZON_BASE_URL`,
передаёт `Authorization: Bearer <BAZON_TOKEN>` только на этот хост, не следует
редиректам, имеет таймаут, лимит размера ответа (2 МиБ) и backoff на чтении для
`409/425/429/5xx` (с учётом `Retry-After`). Запись при таймауте или `5xx`
автоматически не повторяется — сначала проверьте состояние чтением.
Без `BAZON_BASE_URL` при заданном `BAZON_TOKEN` `LoadConfig`/`NewClient`
возвращают ошибку `BAZON_BASE_URL не задан` (при пустом `BAZON_TOKEN` коннектор
выключен и базовый URL не требуется). Файл `bazon.txt` — только документация
для разработчиков; во время работы программа его не читает.

`BAZON_TOKEN` — только access token (AT). Refresh token (RT) и автообновление по
TTL клиент не поддерживает: в [`../bazon.txt`](../bazon.txt) нет endpoint
выдачи/обновления токена, поэтому при истечении срока AT его нужно заменить
вручную в окружении/.env (значение никогда не коммитится и не логируется).

## Как коннектор обращается к API

- **READ-методы** — `GET /<method>` с параметрами в query string. Скаляры
  передаются как `limit=10`, массивы скаляров — повторяющимися ключами
  (`ids=1&ids=2`, `with=chars`), массивы объектов — индексированными скобками,
  как в документации:
  `char_filters[0][field]=oldbarcode&char_filters[0][value]=220100`.
  Тело и `Content-Type` у GET отсутствуют.
- **WRITE- и WRITE_CRITICAL-методы** — `POST /<method>` с JSON-телом.
  Имена полей соответствуют документации:
  - документы: `document_id` (`incomeComplete`, `incomeRevert`, `incomeEditData`,
    `incomeAddItems`, `incomeCreateProduct`, `salePay`, `saleRefund`,
    `saleIssue`, `saleCancel`, `saleEditItemAmount`, `saleEditItemCost`),
    для `saleEditItem*` дополнительно `item_id` и `amount`/`cost`;
  - `salePay`/`saleRefund`: `document_id`, `sum` и др.;
  - `incomeCreate`: `storage_id`, `comment` и др.;
  - `saleCreate`: `contractor_id`, `storage_id`, `items` и др.;
  - `setContractor`: JSON контрагента (`id`, `name`, `type`, `phone`, `email`, …);
  - `setProducts`: `{ "ids": [...], "dry_run": bool, "fields": [{"field", "action", "value"}] }`;
  - `addProductPictures` — единственный метод с `multipart/form-data`:
    поле `product_id` и файлы `photos[]` (JPEG), 1–30 файлов.
- **`batch`** — `POST /batch` с телом
  `{"request":[{"method":"getSales","params":{"limit":10}}, ...]}`.
  Ответ: `{"response":[{...}, ...]}` в порядке вызовов; ошибка отдельного
  вызова приходит на его месте, например `{"error":"VALIDATION_FAILED"}`, и не
  прерывает остальные. В `batch` разрешены только READ-методы, 1–100 вызовов,
  без вложенного `batch`; явный не-GET глагол в элементе отклоняется до сети.
- **Ответы чтения** — документированные конверты: списки
  `{offset, limit, found, documents}` (продажи, приходы, возвраты, списания,
  перемещения), `{..., products}`, `{..., items}` (`getSalesItems`),
  `storages`, `paysources`, `partnames`, `carsrcs`, `users`, `contractors`,
  `operations`, `changes`, `receipts`, `log`; одиночные объекты — `{product}`,
  `{document}`, `{carsrc}` (или `carsrcs`), `{receipt}`, `{contractor}`,
  `{company}`, `{chars}`, `{document_id, locked}`, `{document_id, paid_sources}`.
  Ошибки: `{"code":401,"message":"..."}` или
  `{"error":{"code":"...","message":"...","details":{...}}}`.
- **`setProducts`** возвращает `{matched_count, updated_count}`; при
  `dry_run=true` `updated_count` равен 0. Сервис всегда сначала вызывает
  `setProducts` с `dry_run=true`, показывает `matched_count` и только после
  кода подтверждения отправляет реальный вызов с `dry_run=false`.
- **Пагинация.** `limit` (не более 500) и `offset` (неотрицательный)
  добавляются только к READ-методам, у которых они документированы.
  `getUsers`, `getOrders`, `getCategoryChars`, `getDocumentPaidSources`,
  `isDocumentLocked`, `getCompanySettings` и одиночные методы вызываются без
  пагинации; `id`/`document_id`/`category_id` из запроса сохраняются. Для
  `getOrders` в документации нет описания параметров, поэтому пагинация туда
  не отправляется.

## Уровни доступа (`policy.go`, жёстко в коде)

- **READ:** `getSales`, `getSalesItems`, `getProducts`, `getProduct`,
  `getStorages`, `getReturns`, `getWriteoffs`, `getMovings`, `getIncomes`,
  `getOperations`, `getInventoryChanges`, `getProductPriceLog`,
  `getProductFieldLog`, `getPaysources`, `getCompanySettings`, `getCarsrcs`,
  `getCarsrc`, `getPartnames`, `getCategoryChars`, `getReceipts`, `getReceipt`,
  `getOrders`, `getDocumentPaidSources`, `isDocumentLocked`, `getContractors`,
  `getUsers`, `batch` (только с READ-методами, не более 100, без вложенного
  `batch` и без POST).
- **WRITE:** `setProducts`, `setContractor`, `incomeCreate`,
  `incomeCreateProduct`, `incomeAddItems`, `incomeEditData`, `saleCreate`,
  `saleEditItemAmount`, `saleEditItemCost`, `addProductPictures`.
- **WRITE_CRITICAL:** `incomeComplete`, `incomeRevert`, `salePay`, `saleRefund`,
  `saleIssue`, `saleCancel`.
- Любой другой метод отклоняется до сети. Пагинация: `limit` обрезается до 500,
  `offset` не может быть отрицательным.

## Условия записи

Обычная запись разрешена только при одновременном выполнении:

1. `BAZON_MODE=readwrite`;
2. `dialogId` входит в `BAZON_WRITE_CHATS`;
3. профиль правил моста выставил `dbWriteAllowed=true`;
4. в текущем сообщении есть явный повелительный запрос («создай…», «оплати…»),
   а не вопрос «как создать…».

Для `WRITE_CRITICAL` дополнительно нужен `BAZON_CRITICAL_ENABLED=true` и
подтверждение: бот показывает точное действие (метод, `document_id`/`id`,
сумму) и выдаёт одноразовый 6-значный код «подтверждаю XXXXXX» на 2 минуты.
`setProducts` всегда сначала вызывается с `dry_run=true`, показывает
`matched_count` и только после кода выполняет реальный вызов.

## Приватность

`getUsers` и `getContractors`: телефон/e-mail маскируются (`[скрыто]`), пока
пользователь явно не попросил контакты и профиль правил не разрешил
`allowPII=true`. Поля типа `password`/`token`/`secret` скрываются всегда.
Логи содержат только `method`, `level`, `dialog_id`, `status`, `duration_ms`.

## Подбор деталей, фото и ссылка Авито

Когда клиент хочет подобрать запчасть (например, «нужна левая фара на Toyota
Camry 2012» или «фара левая донор 1001»), `bazon.Service.Handle` обрабатывает
запрос детерминированно, без догадок:

- справочник деталей читается через `getPartnames` (кэшируется в сервисе);
- донор определяется по номеру (`getCarsrc?number=...`, 404 — «донор не
  найден») либо по марке/модели/году через `getCarsrcs`; поиск ограничен
  числом страниц;
- свободные активные позиции ищутся через `getProducts` с
  `category_id=1`, `carsrc_number=<номер донора>`,
  `in_stock_filter=available`, `with=chars_full`; локально отбрасываются
  резерв/архив и позиции, не совпадающие по `chars.chars_part`
  (`partname_id`/`partname_name`, `left_right`, `front_back`);
- показываются только реальные поля карточки: название, цена, состояние,
  донор, `mfrnumber`, `manufacturer`. Если вариантов несколько — бот просит
  номер варианта; если подходящих свободных позиций нет — честно сообщает об
  этом. Если клиент уточняет сторону/деталь без нового донора («а правая?»),
  сохраняется прежний донор и фильтр;
- `pictures_urls` из карточек возвращаются в `Outcome.Photos` (до 6 URL).
  Это именно URL из реального ответа Bazon, а не ссылки в тексте: мост сам
  скачивает их с проверками и загружает в чат изображениями
  (`POST /v1/bots/:botId/files`), а в текст сообщения ссылки не попадают;
- после явного подтверждения выбранного варианта (`да`, номер варианта)
  сервис вызывает `AvitoResolver.FindItemLink(ctx, AvitoQuery{ProductID,
  PartNumber, Name, DonorNumber})`, где `PartNumber` — оригинальный номер
  производителя `mfrnumber`. Возвращённая ссылка проверяется `IsAvitoLink`
  (только `http(s)` и хост `avito.ru` или его поддомен, без credentials и
  lookalike-хостов). Если `AvitoResolver` не установлен, вернул ошибку или
  не-`avito.ru` ссылку, бот честно сообщает, что ссылку получить не удалось,
  и не придумывает объявление.

`AvitoResolver` — интерфейс пакета `bazon`; конкретный HTTP-адаптер живёт в
мосте (`bridge/avito_resolver.go`, `POST` JSON → `{"url": "..."}`). В
официальной документации Авито не подтверждён endpoint поиска объявления по
номеру детали, поэтому пакет не зашивает сторонний API и не угадывает
контракт: без настроенного resolver ссылка честно недоступна. Живые вызовы
Авито/Bazon для этого сценария не выполнялись — проверено на mock-серверах.

## Интеграция с `/chat`

Вопросы с явным признаком данных («покажи список товаров», «какие продажи»,
«покажи остатки») превращаются в READ-вызов; сжатый результат (не более
`BAZON_CONTEXT_RECORDS` записей, нужные поля из документированных конвертов)
добавляется в `text` для `/chat` блоком «Данные из Bazon», каталог и история
для такого вопроса пропускаются. При ошибке чтения в контекст добавляется
сообщение о недоступности данных, чтобы бот не выдумывал ответ. Ответы на
запросы записи формируются напрямую: описание действия, результат API или
безопасная ошибка (без токена и PII).
