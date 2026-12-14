# Индекс свидетельств EK3

[Кандидат `4f445321baa505a1f2a6c0583e9436c4c8bd1d92`](https://github.com/Et3rnalDespa1r/DevSecOps/commit/4f445321baa505a1f2a6c0583e9436c4c8bd1d92) · [Запуск №49364656786](https://github.com/Et3rnalDespa1r/DevSecOps/actions/runs/49364656786) · [Решение о выпуске](release.md)

В обоих архивах в `candidate.txt` указан этот SHA. Go 1.27.5, linux/amd64. ID образа приложения — `sha256:e1bf45d5ca971322b867268c8c1107250bcf1c8c3ed1ce3756a0c40155cfc18a`. При сборке другого коммита изменится метка revision. Этот ID относится только к указанному запуску.

## Первичные результаты

Для скачивания архивов нужен вход в GitHub. Имена тестов ниже можно найти в поле Test файла `go-test.jsonl`.

- [Исходники и тесты](https://github.com/Et3rnalDespa1r/DevSecOps/actions/runs/49364656786/artifacts/16796335979). Оба интеграционных теста PostgreSQL завершились с `Action=pass` под `-race`. В `go-vet.txt` прошли проверка модулей и vet. В `gosec.json` шесть сигналов, в `gitleaks.json` пустой список по истории HEAD, в `govulncheck.json` нет записей finding.
- [Образ и API](https://github.com/Et3rnalDespa1r/DevSecOps/actions/runs/49364656786/artifacts/16795009891). В `smoke-health.json` статус ok. В `smoke-demo.txt` все три аккаунта вошли, участник прочитал каталог до и после пересоздания приложения с прежней БД. В `sbom.cdx.json` 11 компонентов CycloneDX. В `image-scan.json` Trivy проверил бинарник приложения и не сообщил об уязвимостях. Образ PostgreSQL этот отчёт не охватывает.

## От угрозы до результата

| Связь | Проверяемый факт | Код и автоматизация | Результат на 4f44532 |
| --- | --- | --- | --- |
| T-01/T-02 → SR-01–03 → D-01 | Защищённые операции требуют входа. Сервер проверяет роль, область чтения и фильтр выдач по получателю | [Авторизация](../../cmd/inventory/auth.go), [тесты](../../cmd/inventory/auth_test.go), [проверка маршрутов на PostgreSQL](../../cmd/inventory/inventory_test.go) | TestAuthLoginSessionsAndPermissions и TestInventoryPostgresDemoBootstrapAndScopedLists прошли. Чужой ID в фильтре не открывает чужие записи |
| T-03 → часть SR-04 → D-01 | Соль, хеш пароля и хеш токена в серверном хранилище | [Аутентификация](../../cmd/inventory/auth.go), [тесты](../../cmd/inventory/auth_test.go) | TestAuthLoginSessionsAndPermissions прошёл. Способ хранения проверяется по коду |
| T-03 → часть SR-04 → D-05 | Защита секретов в ответах, журналах и Git | [Обработка ошибок](../../cmd/inventory/auth.go), [проверки](../../cmd/inventory/auth_test.go), [workflow](../../.github/workflows/ek3.yml) | Gitleaks не нашёл совпадений. Полнота проверки журналов не подтверждена |
| T-04/T-05 → SR-05/06 → D-02 | Выдача и возврат сохраняют согласованное состояние; одновременно активна одна выдача | [Операции](../../cmd/inventory/inventory.go), [схема](../../db/schema.sql), [тесты PostgreSQL](../../cmd/inventory/inventory_test.go) | TestInventoryPostgresLifecycle прошёл, включая конкуренцию, откат и повтор возврата после ремонта и новой выдачи |
| T-06 → SR-07 → D-03 | Параметры передаются отдельно от SQL. Поля запроса ограничены контрактом операции | [Декодирование и запросы](../../cmd/inventory/inventory.go), [проверки ввода](../../cmd/inventory/inventory_test.go) | TestInventoryRequestValidation и сверка двух сохранённых значений в PostgreSQL прошли |
| T-07 → часть SR-08 → D-04 | Ограничение размера тела и длительности запроса к БД | [Ограничения](../../cmd/inventory/inventory.go), [проверки размера](../../cmd/inventory/inventory_test.go) и [таймаута health-check](../../cmd/inventory/main_test.go) | body_limit и TestHealthDeadline прошли. Исчерпание пула отдельно не проверено |
| T-08 → аспект SR-01/SR-04 → D-05 | Ответ health-check при отказе БД сообщает статус без внутренних деталей | [Обработчик](../../cmd/inventory/main.go), [тест](../../cmd/inventory/release_test.go) | TestHealthDatabaseFailureDoesNotDiscloseDetails прошёл |

## Что удалось проверить через HTTP

В отдельном стеке Compose на runner CI ZAP работал с ролью сотрудника по [описанию API](openapi.yaml). В `dast-summary.json` запрос каталога без сессии получил 401, с сессией 200. Сканер завершился с кодом 2. В `zap-report.json` и `zap-report.html` четыре группы предупреждений и информационных сообщений. Их разбор есть в [реестре](release.md).

В `dast-coverage.json` есть успешные чтения каталога и выдач, 100 ответов 201 на создание карточки и 125 ответов 200 на изменение. Все 360 попыток выдачи получили 400. Для возврата есть один 400 и 121 ответ 404. Строки со статусом 0 за ответ сервера не считаем. Успешные переходы состояния подтверждены через обработчики и PostgreSQL. Сквозная проверка этих переходов через сеть остаётся открытой.
