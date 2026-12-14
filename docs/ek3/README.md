# Кандидат EK3 «Инвентарь»

Сервис на Go и PostgreSQL для каталога, выдачи и возврата клубного инвентаря. Кандидат предназначен для локального учебного стенда с вымышленными аккаунтами. Точкой входа служит [паспорт проекта](../../PROJECT.md).

## Сборка и запуск

Для локальной сборки используйте Go 1.27.5. Выполните `go test ./...` и `go vet ./...`. Для сборки укажите временный путь вне репозитория через `go build -o <путь-к-бинарнику> ./cmd/inventory`. Для проверки PostgreSQL понадобится отдельная тестовая база с правом создавать тестовую схему. Укажите её URL в `INVENTORY_TEST_DATABASE_URL` и повторите `go test -count=1 -v ./...`. Тест использует отдельную временную схему. Чтобы отдельно проверить конкурентную выдачу, откат при сбое и повторный возврат, выполните `go test -count=1 -v -run '^TestInventoryPostgresLifecycle$' ./cmd/inventory`.

Для контейнерного стенда используйте Docker Compose. Задайте локально отдельный `INVENTORY_DB_PASSWORD` из букв и цифр, `INVENTORY_DEMO_BOOTSTRAP=1` и три разных учебных пароля длиной 12–256 байт в `INVENTORY_DEMO_STAFF_PASSWORD`, `INVENTORY_DEMO_MEMBER_A_PASSWORD` и `INVENTORY_DEMO_MEMBER_B_PASSWORD`. Соберите образ из чистой рабочей копии на коммите кандидата. Пример для PowerShell:

```powershell
$revision = git rev-parse HEAD
if ($LASTEXITCODE -ne 0) { throw 'Не удалось определить SHA кандидата' }
docker compose build --build-arg "SOURCE_REVISION=$revision" app
if ($LASTEXITCODE -ne 0) { throw 'Сборка образа завершилась ошибкой' }
$image = (docker image inspect inventory-ek3:local | ConvertFrom-Json)[0]
if ($LASTEXITCODE -ne 0) { throw 'Не удалось проверить образ' }
if ($image.Config.Labels.'org.opencontainers.image.revision' -ne $revision) { throw 'SHA образа не совпадает с SHA кандидата' }
"image_id=$($image.Id) platform=$($image.Os)/$($image.Architecture) revision=$revision"
docker compose up --no-build --wait --wait-timeout 90
```

Для сравнения с [запуском CI](evidence.md) используйте исходники 4f44532. Сверьте `revision` с полным SHA. ID локальной сборки может отличаться. Compose дожидается готовности PostgreSQL и приложения. `GET /healthz` на `127.0.0.1:8080` по умолчанию возвращает `200` и `{"status":"ok"}` при готовой БД, при сбое — `503` с нейтральным сообщением. Чтобы проверить готовность учебных аккаунтов и исходного каталога, войдите под `member-a` и выполните `GET /items`.

`docker compose down` останавливает стенд и сохраняет том базы. Для повторного запуска используйте прежние пароли. Для свежего стенда используйте другое имя проекта Compose и свободный `APP_PORT`.

Для запуска Go напрямую примените SQL в порядке `db/accounts.sql`, `db/schema.sql`, `db/seed.sql` к выделенной тестовой базе. Передайте её URL в `DATABASE_URL`, задайте те же параметры учебных учётных записей и запустите `go run ./cmd/inventory`.

## Рабочие операции

Войдите под учебной учётной записью `staff`, `member-a` или `member-b` через `POST /login` с JSON-полями `login` и `password`. Возвращённый токен используется в заголовке `Authorization: Bearer …`.

| Операция | Доступ |
| --- | --- |
| `GET /items` | Участник или сотрудник |
| `POST /items`, `PATCH /items/{id}` | Сотрудник |
| `GET /loans`, `GET /loans/{id}` | Участник видит свои записи, сотрудник видит все |
| `POST /loans`, `POST /loans/{id}/return` | Сотрудник |

`GET /items` и `GET /loans` возвращают до 100 записей в порядке возрастания `id`. Запрашивайте первую страницу без `after`. Чтобы перейти к следующей, передайте положительный `id` последней записи как `after`. Пустой массив означает конец списка.

Сотрудник может сузить список выдач через `GET /loans?recipient_id=<положительный-id>`. При переходе между страницами передавайте тот же `recipient_id` вместе с `after`. Область чтения участника по-прежнему ограничена его выдачами. При указании чужого `recipient_id` он получает пустой список.

Сквозной сценарий для проверки готовности: сотрудник выдаёт доступный предмет участнику, участник видит запись в своём списке, сотрудник оформляет возврат. Пригодный предмет снова доступен для выдачи, история сохраняется в PostgreSQL.

- Для выдачи передайте `item_id`, `recipient_id` и будущее `due_at` в формате RFC 3339. ID предмета доступен в каталоге, ID учебных пользователей можно уточнить запросом `SELECT id, login FROM inventory_accounts ORDER BY id` на стенде.
- Для возврата передайте `condition_description` и `usable`. Для мутаций передавайте `Content-Type: application/json`.

## Свидетельства и решение

- [Индекс свидетельств](evidence.md) связывает требования, код и проверки.
- [Реестр и решение о выпуске](release.md) фиксирует разбор результатов, блокеры и условия пересмотра.
- [Вклад участников](../../CONTRIBUTIONS.md#ek3) и [использование ИИ](../../AI_USAGE.md#ek3) показывают происхождение изменений.

## Защита

Короткий пример для показа — [повтор старого возврата](../../cmd/inventory/inventory_test.go#L229). После ремонта предмет выдан снова. Если старый запрос освободит его, каталог позволит выдать занятую вещь. Тест проверяет два ответа 409, затем сравнивает историю и состояние карточки. В выводе команды из раздела сборки должен быть `PASS: TestInventoryPostgresLifecycle`. При `SKIP` проверьте INVENTORY_TEST_DATABASE_URL. Общий статус пакета при пропуске не доказывает, что сценарий выполнялся.

| Участник и автор PR | Маршрут демонстрации |
| --- | --- |
| M1 · [`suprend`](https://github.com/Et3rnalDespa1r/DevSecOps/pull/6) | T-01/T-02 → SR-01–03 → D-01 → проверка роли и области чтения → результат CI |
| M2 · [`Et3rnalDespa1r`](https://github.com/Et3rnalDespa1r/DevSecOps/pull/7) | T-04/T-05 → SR-05/06 → D-02 → выдача и возврат в транзакции → проверка PostgreSQL |
| M3 · [`obladaetplayersclub`](https://github.com/Et3rnalDespa1r/DevSecOps/pull/8) | T-08 → аспект SR-01/SR-04 → D-05 → нейтральный ответ `/healthz` → тест и фактический артефакт |

Регламент и состав сдачи: [EK3](https://github.com/hse-rbpo-bachelor-2026/course/blob/main/assessment/EK3.md).
