# evo CMCP — CLI и MCP-сервер для Cloud.ru Evolution

**evo CMCP** — командная строка и MCP-сервер для [Cloud.ru Evolution](https://cloud.ru).
Один инструмент управляет облаком и для человека, и для AI-агента:
виртуальные машины, диски, сети и балансировщики, DNS, Managed Kubernetes,
PostgreSQL, Kafka, Redis, Object Storage, секреты и сертификаты, Artifact
Registry и Container Apps — и развёртывает `docker-compose`-проект на ВМ одной
командой. Команда — `evo`. Страницы входа `evo login` в браузере называются
**Evolution CMCP** — это тот же evo.

- **CLI для человека и скриптов**: `evo vm list`, `evo deploy`,
  `evo k8s kubeconfig …`; у каждой команды есть `--json` и
  [стабильные коды выхода](docs/exit-codes.md).
- **MCP-сервер для AI-агентов** (Claude Code, Cursor и др.): `evo mcp` по stdio
  или Streamable HTTP, в том числе в Docker. У каждого инструмента MCP есть
  команда CLI. Обычно её `--json` совпадает с ответом инструмента. Исключений семь —
  `evo deploy`, `evo destroy`, `evo doctor`, `evo agent skill` и три совместимых
  со старыми скриптами алиаса. [Форматы ответов всех семи команд](docs/mcp.md#ответ-инструмента-и---json-команды).
- **Ничего платного без согласия**: создание ресурсов и удаление данных
  показывают превью с ценой и ждут подтверждения — одинаково у человека и у
  агента.

**CREW edition** — редакция для команд Cloud.ru. Вопросы и ошибки — в
[Issues](https://github.com/shatim-ops/evo-cli/issues/new/choose); уязвимость —
не в Issues, а приватным отчётом: [SECURITY.md](SECURITY.md).

## Возможности (v1.9.1, 27.11.2026)

**Переход на 1.10.** `evo vm create`, `evo deploy apply` и шаг ВМ стека используют SSH или передают владельцу путь к личному файлу (`access_file`, в стеке `access_files`). В личном CLI на Unix после `evo login --for me` с тем же ключом сохраняется разовая выдача пароля; на Windows файловый вариант доступа и создание публичной ВМ с генерируемым паролем без публичного SSH-ключа в личном CLI после `evo login --for me` завершаются с `CONFIG_INVALID` (код выхода 2) до создания ресурсов (приватная ВМ в личном CLI сохраняет разовую выдачу пароля) — для создания публичной ВМ на Windows передайте публичный SSH-ключ. [Создание ВМ и каталог настроек](docs/guide.md#6-вм-с-ос-или-продуктом-из-маркетплейса). Ошибки чтения каталога образов и проверки видимости в проекте в `evo vm create`, `evo deploy`, `evo deploy plan` (включая `.evo.yaml`), `evo init --image` и `evo image get` передают исходную причину и код выхода (1, 2, 5, 130) вместо ложного `NOT_FOUND` (4); карточка `evo image get` при непроверенной видимости остаётся с кодом 0, `project_visibility_checked: false` и без команды создания. Команды и инструменты чтения `*_get` также отклоняют пробельные селекторы, не-UUID значения в UUID-полях (в том числе имя, фрагмент имени и UUID с внешними пробелами в `image_id` — для текстового поиска используйте аргумент `image` или `evo image get`, для UUID уберите внешние пробелы) и непустые некорректные селекторы ВМ в `vm_get` локально до запроса к API: с `reason: USAGE` и кодом выхода 1 в CLI (`isError: true`, `reason: USAGE` в MCP). Для всех команд и инструментов строковые аргументы `id`/`*_id`, принимающие только идентификатор, проверяют объявленный формат (`uuid`, локальные `plan-id` вида `plan-<12 hex>` и `stack-job-id` вида `stk-<10 hex>`, включая `project_id` в том числе под `evo mcp --allow-project` и в `stack_plan`) и взаимоисключающие аргументы локально до первого HTTP-запроса и превью: пустые, пробельные и некорректные значения отклоняются с `reason: USAGE` и кодом выхода 1 в CLI (`isError: true`, `reason: USAGE` в MCP), а именованные селекторы сохраняют прежнее поведение. При ответе Container Apps с HTTP 200 и непустым объектом ошибки операции (`op.Error`) команды `evo ca deploy` и MCP `ca_deploy` возвращают `API_ERROR` (код выхода 5 в CLI; `isError: true`, `reason: API_ERROR` в MCP) вместо прежнего ложного успеха (`status: deploying`, код 0). При ответе S3 с HTTP 404 без подтверждённого S3 XML (`NoSuchBucket`/`NoSuchKey`), а также при любом HTTP 404 на странице продолжения `evo s3 ls` / MCP `s3_ls` (в том числе с подтверждённым XML `NoSuchBucket`/`NoSuchKey`) команды чтения S3 (`evo s3 ls`, `evo s3 get`, MCP `s3_ls`, `s3_get`) возвращают `API_ERROR` (код выхода 5 в CLI; `isError: true`, `reason: API_ERROR` в MCP) вместо `NOT_FOUND` (4); подтверждённые `NoSuchBucket` и `NoSuchKey` сохраняют `NOT_FOUND` на первой странице списка и в `s3 get`/`s3_get`. Некорректные ответы списков (`HTTP 206` и `Content-Range`, пустые имена бакетов и ключи объектов в S3, `null` или отрицательные `offset`/`total` в Compute) также возвращают `API_ERROR` (код 5) вместо успеха (код 0). Пустые и пробельные значения параметров выбора (`kms_key_id`, `flavor`, `specification_id`, `attach_to` в `disk_create`, включая вложенные поля манифеста `stack_plan`) в CLI и MCP отклоняются до превью с `reason: USAGE` (код выхода 1 в CLI; `isError: true`, `reason: USAGE` в MCP) вместо умолчания, непривязанного диска, поиска ВМ, превью или успеха. При недоступном для записи каталоге намерений `.evo/intents/` вызовы без `--yes` / `confirmed=true` и повторный запрос согласия после прерванной операции сразу возвращают `CONFIG_INVALID` (код выхода 2 в CLI; `isError: true`, `reason: CONFIG_INVALID` в MCP) вместо вопроса о согласии (код 3), сохраняя ответ об уже выполняющейся операции и превью команд CLI с `--dry-run` (код 0). В `evo backup create` и MCP `backup_create` одноимённая копия с неопределённым или неполным источником (отсутствующие, пустые, `null` или неизвестные `resource_type` либо отсутствующие/пустые/`null` `resource_id`/`resource`), несколько точных готовых копий одного источника и точная готовая копия с пустым, пробельным или невалидным (не-UUID) ID возвращают `API_ERROR` (код выхода 5 в CLI; `isError: true`, `reason: API_ERROR` в MCP) вместо `already_exists` (код 0) или перехода к созданию. В превью создания ВМ (`provision`, `deploy_apply`, создание новой ВМ в `deploy`) имя создаваемого floating IP передаётся элементом `{"key": "floating_ip_name", "value": "<имя>"}` в `preview.params` (в CLI `--json` — внутри `preview.details.preview.params` на начальном превью и `error.details.preview.params` на ошибке повторного подтверждения), а при обновлении существующего развёртывания без внешнего IP в `deploy` — отдельным полем `floating_ip_name` (в CLI `--json` — `preview.details.floating_ip_name`); предупреждение о смене выбора или истечении превью возвращается в поле `warning` в MCP и в `error.message` в CLI `--json` (отдельного поля `error.details.warning` в CLI нет). При смене выбранного floating IP после превью или истечении срока превью (TTL 15 мин; для `deploy_apply` также ограничено сроком плана): в **MCP (`provision`, `deploy`, `deploy_apply`)** подтверждённый вызов останавливается до `POST` с `status: "confirmation_required"` (`isError: true`), `warning`, обновлённым превью и новым `preview_token` (включая повторную смену выбора и случай, когда в `deploy_apply` ВМ уже создана — в ответе возвращается `vm_id`, а повтор с новым `preview_token` подхватывает ВМ без дублирования); в **CLI `evo deploy apply`** различаются три состояния — при смене выбора внутри действующего превью обновлённый выбор сохраняется на диске и возвращается код выхода 3 (`CONFIRMATION_REQUIRED`) с предупреждением в `error.message`, новым `preview_token` (`error.details.preview_token`) и подсказкой со скрытым флагом `--confirm-preview <токен> --yes` (в том числе после частичного создания ВМ с `vm_id`), при истечении TTL превью (15 мин) при действующем плане прежний токен недействителен и требуется заново проверить выбор и получить актуальное подтверждение (возможен дополнительный цикл с кодом 3, `floating_ip_name_checked=false` и без подсказки `--confirm-preview` до повторного сохранения проверенного превью; платных записей без согласия нет), а при истечении срока самого плана требуется построить новый план; в **CLI `evo deploy` и `evo vm create`** при смене выбранного floating IP между превью и `POST` (включая `--yes`, а в `evo deploy` также устаревший `--confirm-preview` после смены списка floating IP) выполнение останавливается до `POST` с кодом выхода 3 (`CONFIRMATION_REQUIRED`), предупреждением в `error.message`, обновлённым превью с новым именем и новым `preview_token` (`evo vm create` флаг `--confirm-preview` не принимает). Кроме того, MCP `provision` (и `evo tools call provision`) без явного `name` выбирает предсказуемое свободное имя `evo-vm`, `evo-vm-2`, … вместо имени с временной меткой (в CLI `evo vm create` позиционный `<name>` остаётся обязательным). В `evo deploy`, `evo deploy apply`, `evo vm create`, MCP `deploy`, MCP `deploy_apply` и MCP `provision` отказ привязки (включая `PUT` 404/500, если контрольное чтение после сбоя `PUT` не подтвердило привязку адреса к целевой ВМ в состоянии `in_use`/`active`, и пустой `fip.IPAddress` без подтверждения на единственном основном интерфейсе), противоречие `floating_ip_id`/`floating_ip.id`, расхождение `VMIP` или неподтверждённая привязка floating IP к целевой ВМ на всех ветках (загрузочный адрес, позднее резервирование, восстановление записанного адреса, проверка интерфейса ВМ — в том числе при повторном `deploy` с заполненным `VMIP` до проверки TCP 22 и SSH — и `PUT` с контрольным чтением, кроме явной отмены и исчерпания бюджета времени вызова) останавливает операцию до TCP 22 и SSH с `API_ERROR` (код выхода 5 в CLI вместо прежнего 0, 1 или 4; `isError: true`, `reason: API_ERROR` в MCP) и `status: partial` (`error.details.vm_id`, для `deploy apply` `error.details.plan_id` и при наличии пригодного/записанного ID `error.details.floating_ip_id` в CLI `--json`; `vm_id` и при наличии ID `deployment.floating_ip_id` в MCP `deploy`; `vm_id`, `plan_id` и при наличии ID `floating_ip_id` в MCP `deploy_apply`, `vm_id` и `floating_ip_id` в `provision`, без `floating_ip_id` если ID не было; `FloatingIPID` при пустом `VMIP` и `floating_ip_unconfirmed: true` в state) с приоритетом восстановления записанного адреса без резервирования второго; для Cloud.ru в `deploy` и `provision` дополнительно принимается устойчиво подтверждённое состояние порта `down` при совпадении владельца ВМ и основного интерфейса (3 последовательных чистых чтения или 2 при ограниченном бюджете вызова), тогда как `deploy apply` / `deploy_apply` сохраняет строгий контракт только для `in_use`/`active`. В `deploy apply` план сохраняется для продолжения с тем же `plan_id` и `--vm-id`/`vm_id` вместе с персистентной привязкой продолжения (при исчезновении ВМ и очистке state подтверждённый вызов отказывает с `VM_NOT_FOUND`, код 4, без создания новой ВМ; при исчезновении `floating_ip_id` после превью с `creates: []` — останавливается с `confirmation_required`, код 3, и обновлённым превью с `creates: ["floating_ip"]`), а ожидающий адрес в `creating`/`attaching` отдельно сохраняет план и `floating_ip_id` до подтверждения без `API_ERROR` и без запуска SSH. Кроме того, `evo logs`, CLI `evo verify` и MCP `logs` при карточке ВМ с неоднозначным основным интерфейсом (0 или более одного `primary=true` либо пустой ID) останавливаются до SSH и сетевых проб с `API_ERROR` (код 5). Защита от повторного создания после потерянного ответа расширена на `evo vm create` и MCP `provision`: при пустом списке после обрыва `evo vm create --yes` останавливается с `reason: CONFIRMATION_REQUIRED` (код 3) вместо повторного POST, MCP `provision` с `confirmed=true` возвращает `status: confirmation_required` с `interrupted.retry_confirmation` (в схему `provision` добавлен одноразовый аргумент `retry_confirmation`), а нечитаемая квитанция создания останавливает вызов до отправки с `reason: CONFIG_INVALID` (код 2). После истечения `madeMaxAge` (2 ч) квитанция принятого создания больше не удаляется автоматически по возрасту: при продолжающейся операции (`done=false`) повтор возвращает `status: waiting` с `repeat_of` (код 0) без второго POST, при неизвестном исходе (ошибка чтения, недоступный список или нечитающий следующий шаг) сохраняет квитанцию и возвращает `CONFIRMATION_REQUIRED` (код 3 в CLI, `status: confirmation_required` с `isError: true` в MCP), а к обычному новому созданию переходит только после подтверждённого отказа операции или подтверждённого отсутствия ресурса.

**Ресурсы облака.** Виртуальные машины, диски, образы и продукты
маркетплейса; VPC, подсети, группы безопасности и их правила, floating IP,
балансировщики и группы целей, SNAT-шлюзы; публичные и приватные зоны DNS;
Managed Kubernetes с группами узлов, плагинами, `kubectl` и `helm`;
PostgreSQL (базы, пользователи, резервные копии), Kafka и Redis; Object
Storage; Secret Manager и Certificate Manager, в том числе Let's Encrypt;
Artifact Registry и Container Apps. Только чтение — биллинг и FinOps, журнал
аудита, метрики, сервисные аккаунты и квоты.

**Сценарии одной командой.**
- `evo deploy` — `docker-compose`-проект на ВМ: ВМ, публичный адрес, порты,
  Docker и `docker compose up`, проверка (`evo verify`), логи (`evo logs`) и
  удаление (`evo destroy`).
- `evo stack` — набор ресурсов по одному манифесту: план с ценой, применение,
  ход и удаление.

**Эксплуатация.**
- ВМ: запуск, остановка, перезагрузка, смена конфигурации (`evo vm start`,
  `stop`, `reboot`, `resize`), консоль (`evo vm console`) и сводная
  диагностика (`evo vm get --diagnose`).
- Kubernetes: группы узлов — просмотр, масштабирование, удаление; ход
  операций кластера.
- Сеть: правила групп безопасности по одному (`evo vpc sg-rule-create`,
  `sg-rule-delete`), открыть и закрыть порты приложения (`evo vpc open-ports`,
  `close-ports`).
- Резервные копии ВМ и дисков: создание, список, восстановление диска из
  копии, удаление (`evo backup`).
- Журнал изменений `.evo/history/`: что evo менял в облаке, когда и по чьему
  согласию; `evo history --check` показывает, чего уже нет в облаке.

**Ничего платного без согласия.**
- Создание ресурсов и удаление данных сначала показывают превью: проект,
  зону, подсеть, группу безопасности, всё, что evo выбирает сам, и цену — из
  API расчёта Cloud.ru или оценкой по тарифу с пометкой. Без подтверждения
  ничего не создаётся.
- Вызов, который платформа заведомо отвергнет, отказывает до вопроса о
  согласии и называет причину.
- Опасные изменения требуют явного подтверждения: порт «всему интернету» на
  общей группе безопасности, удаление последнего правила SSH к своему
  развёртыванию.

**Надёжность.**
- Повтор безопасен: повторное создание не плодит дублей и не создаёт второй
  платный ресурс после оборванного ответа, повторное удаление уже удалённого
  отвечает `already_deleted`.
- «Создано» и «удалено» значат, что облако это сделало; долгие операции
  называют состояние ресурса и следующий шаг.
- Оборванный вызов не теряется: evo записывает намерение до отправки в облако,
  `evo doctor` называет прерванный вызов.

**Для AI-агентов (MCP).**
- MCP-сервер: более 150 инструментов по stdio или Streamable HTTP, в том числе в Docker; у
  каждого — команда с тем же ответом в `--json`.
- Отбор групп инструментов (`--toolsets`), режим только на чтение
  (`--read-only`), ограничение проектов (`--allow-project`), HTTP с
  аутентификацией и маскированием секретов.
- Значения из облака помечены в ответах как недоверенные (`_untrusted`), а
  отказы не повторяют введённые значения — защита агента от инструкций,
  спрятанных в данных.
- `evo agent setup` подключает сервер к Claude Code, Claude Desktop, Cursor,
  VS Code, Gemini и Codex одной командой и ставит правила для агента.

**Для человека и скриптов.**
- Вход через браузер (`evo login`): ключ выпускается после входа в Cloud.ru,
  отдельные профили для себя и для агента; `evo logout` удаляет ключ.
- `evo whoami` и `evo doctor` проверяют ключ, роли, срок и окружение.
- Ресурсы можно указывать по имени; Tab дополняет имена и id; списки
  фильтруются по зоне, состоянию, имени и другим полям.
- Стабильные коды выхода и `--json` у каждой команды; русский интерфейс,
  английский — с `EVO_LANG=en`.
- Журнал сессии `evo diag` для разбора проблем — без значений аргументов.
- При удалении Container Apps инструмент `ca_delete` с `wait: true` ждёт до 45 секунд,
  а `evo ca delete --wait` — до 2 минут. Если получен `deleting`, проверяйте
  приложение через `ca_get` с `next_args` или `evo ca get <имя>` до `NOT_FOUND`.

**При переходе на 1.10.** В MCP (stdio и HTTP) прямое подтверждение `destroy` с `confirmed=true` по `name` без `vm_id` для существующей ВМ отклоняется с `USAGE`: запрашивайте превью и передавайте `vm_id` (`target.id` из превью); CLI `evo tools call destroy --yes` переносит `vm_id` автоматически. Подтверждение MCP `deploy` с `confirmed=true` (включая новый процесс, перезапуск сервера и продолжения незавершённого развёртывания из `logs`/`verify`) требует одноразовый `preview_token` из последнего превью `confirmation_required` (или из `next_args` ответа `status: deploying`); без актуального `preview_token` возвращается свежее превью без изменений в облаке.

**При переходе на 1.9.1.** Если ответ API Redis или Kafka оборвался, содержит неверный токен продолжения или `null` вместо страницы, массива `clusters` либо его элемента, команды `evo redis list` и `evo kafka list` завершаются с кодом 5 (`API_ERROR`). Проверяйте код выхода, в MCP — `result.isError`. Та же ошибка останавливает `evo redis create` и `evo kafka create` при проверке имени и вызовы MCP с `--allow-project`, которым нужен список для проверки проекта кластера. Для PostgreSQL повреждённая или неполная страница также даёт `API_ERROR` в `evo pg list` и останавливает `evo pg create` до создания кластера.

Если для `evo deploy plan` образ указан явно, ошибка чтения каталога проекта теперь передаётся в CLI и MCP. При тайм-ауте можно повторить чтение. При `AUTH_FAILED` с `access_denied: true` проверьте права и сохраните выбранный образ.

После удаления ВМ `evo destroy --json` при неполной уборке возвращает `status: partial` и `cleanup_pending: true` с кодом 0. В скрипте проверяйте `status == "destroyed"`. Освобождение плавающего IP подтверждает ответ 404 на чтение по ID этого адреса. Если осталась старая квитанция или запрос на создание не получил ответа, владелец может сверить исход операции, закрыть квитанцию и завершить удаление в том же каталоге. [Восстановление после удаления](docs/guide.md#если-после-удаления-вм-осталась-квитанция-плавающего-ip) · [Миграция в CHANGELOG](CHANGELOG.md#миграция) · [Анонс 1.9.1](docs/release-notes/v1.9.1.md).

Что изменилось от версии к версии и ломающие изменения с инструкцией «было →
стало → что поменять» — в [CHANGELOG.md](CHANGELOG.md#миграция); анонс выпуска —
[docs/release-notes/v1.9.1.md](docs/release-notes/v1.9.1.md).

## Что понадобится

- **Учётная запись Cloud.ru Evolution** и проект, в котором вы администратор:
  evo сам выпустит ключ доступа вашими правами после входа через браузер
  (`evo login`). Ключ, созданный вручную в личном кабинете, тоже подойдёт —
  [docs/auth.md](docs/auth.md).
- Для `evo deploy` — исходящий доступ с вашей машины на порт 22 создаваемой ВМ
  (SSH).
- Для `evo k8s kubectl/apply/helm` — установленные `kubectl` и `helm`
  ([docs/install.md](docs/install.md#kubectl-и-helm)). Остальное работает без
  зависимостей: бинарь статический.

### Быстрее всего — через AI-агента

Если вы работаете с агентом (Claude Code, Claude Desktop, Cursor, VS Code,
Gemini CLI, Codex), скопируйте ему это сообщение:

```text
Установи и настрой evo — консольную утилиту и MCP-сервер Cloud.ru Evolution — по инструкции https://github.com/shatim-ops/evo-cli/blob/main/docs/agent-setup.md. Проверь установку, запусти вход в Cloud.ru через браузер и подключи evo к себе как MCP-сервер. Доступ я выдам сам на странице входа; ключи и секреты у меня не спрашивай.
```

Агент поставит evo, запустит `evo login` и подключит evo к себе. От вас —
войти в Cloud.ru в браузере, выбрать проект и нажать «Выдать доступ»: агент
не может нажать эту кнопку за вас, а секрет ключа не проходит через чат.
Вход через браузер работает, когда агент и браузер — на одной машине;
подробности — [docs/agent-setup.md](docs/agent-setup.md).

## Установка

Linux и macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/shatim-ops/evo-cli/main/install.sh | sh
evo version
```

Скрипт ставит последний стабильный релиз, проверяет sha256 архива и, если
установлен `cosign`, подпись релиза, и кладёт бинарь в `~/.local/bin` (под
root — в `/usr/local/bin`). Конкретная версия —
`CLOUDRU_VM_VERSION=v1.6.0` перед `sh` (см. [install.md](docs/install.md)).

Windows: скачайте `evo_<версия>_windows_amd64.zip` (или `arm64`) из
[Releases](https://github.com/shatim-ops/evo-cli/releases), распакуйте `evo.exe`
в каталог из `PATH` — пошагово с проверкой sha256 в
[docs/install.md](docs/install.md#windows). Там же ручная установка, проверка
подписи, Gatekeeper (macOS) и SmartScreen (Windows).

## Обновление

**CLI.** Linux и macOS — тот же запуск `install.sh`: он заменит бинарь на
последний стабильный релиз. Windows — замените `evo.exe` новым из
[Releases](https://github.com/shatim-ops/evo-cli/releases). Проверка:

```sh
evo version
```

Профиль (`evo configure`) и ключ при обновлении сохраняются. Перед обновлением
на следующую минорную версию прочитайте раздел «Миграция» её
[CHANGELOG](CHANGELOG.md#миграция-1).

**Уведомления о новых версиях.** `evo doctor` и `evo mcp` не чаще раза в 24 часа
проверяют последний стабильный тег релиза на `https://github.com/cloud-ru/evo-cmcp/releases/latest` (один `HEAD`-запрос без скачивания тела) и сообщают о выходе
новой стабильной версии (подробнее и как отключить — [docs/install.md](docs/install.md#проверка-наличия-новой-версии) и [SECURITY.md](SECURITY.md)). Бинарь сам не скачивает программы и не обновляется автоматически.

**Локальный агент (Claude Code, Cursor и др.).** Клиент запускает `evo mcp` из
`PATH`, поэтому новый бинарь он подхватит при следующем запуске сервера:
начните новую сессию агента (в Claude Code — или переподключите сервер в
`/mcp`). Правила для агента обновите той же командой, что их поставила, — она
кладёт правила текущей версии evo:

```sh
evo agent setup --client claude-code --skill
```

## Быстрый старт

Впервые? Пошаговое руководство — [docs/guide.md](docs/guide.md).

Вход — через браузер: `evo login` выпустит ключ вашими правами в выбранном
проекте. Если ключ уже есть — `evo configure`
([docs/auth.md](docs/auth.md)).

Строки, которые начинаются с `#`, — пояснения к командам. В zsh (оболочка по
умолчанию на macOS) скопированный комментарий без настройки даёт ошибку
«command not found: #»: включите комментарии один раз —
`echo 'setopt interactivecomments' >> ~/.zshrc && source ~/.zshrc` — или
копируйте только сами команды.

```sh
# вход в Cloud.ru через браузер: проект и ключ → профиль "default"
evo login
# ключ принят IAM, какой проект выбран
evo whoami
# конфиг, права файлов, доступность API
evo doctor
# ВМ проекта
evo vm list

# каталог с docker-compose.yml
cd my-app
# .evo.yaml: зона и образ из API
evo init
# что будет создано и сколько стоит; ничего не создаёт
evo deploy --dry-run
# ВМ + публичный IP + docker compose up -d
evo deploy
# порты приложения отвечают
evo verify
# логи контейнеров
evo logs -f
# удалить ВМ и освободить IP
evo destroy
```

Зону лучше выбрать явно (`evo vm zones` показывает, какие открыты для новых
ресурсов): подробности и другие известные ограничения — в
[docs/troubleshooting.md](docs/troubleshooting.md).

## Подключить к AI-агенту

Быстрее всего — одной вставкой: скажите агенту «Настрой evo по
https://github.com/shatim-ops/evo-cli/blob/main/docs/agent-setup.md». Он
проверит evo, запустит `evo login` и подключит evo к себе; доступ в
браузере выдаёте вы ([docs/agent-setup.md](docs/agent-setup.md)).

После `evo configure` агент получает те же возможности через MCP. Проще всего —
одной командой: она дополняет файл настроек клиента (другие серверы остаются),
перед записью показывает diff и спрашивает согласие:

```sh
evo agent setup --client claude-code          # claude-desktop, cursor, vscode, gemini, codex; gigaagent — печать
evo agent setup --client claude-code --skill  # и правила для агента (docs/agent-skill.md)
```

Вручную — Claude Code:

```sh
claude mcp add --transport stdio --scope project evo -- evo mcp
```

Cursor — `~/.cursor/mcp.json` (или `.cursor/mcp.json` в проекте):

```json
{ "mcpServers": { "evo": { "command": "evo", "args": ["mcp"] } } }
```

Агент не создаёт и не удаляет ничего платного без вашего согласия: изменяющий
инструмент сначала возвращает превью с ценой и ждёт подтверждения человека.
HTTP-режим, Docker-образ, отбор групп инструментов (`--toolsets`), ограничение
проектов (`--allow-project`) и режим только на чтение для агента без
присмотра (`--read-only`) — [docs/mcp.md](docs/mcp.md); полный список
инструментов (их более 150) — в [docs/tools.md](docs/tools.md).

## Команды

| Команда | Что делает |
|---|---|
| `vm`, `disk`, `vpc` | ВМ (в том числе запуск, остановка, перезагрузка, смена конфигурации, консоль), диски, сети, подсети, группы безопасности и их правила, порты (`vpc open-ports`), floating IP |
| `backup` | резервные копии ВМ и дисков: создание, список, восстановление диска, удаление |
| `history` | журнал изменений evo в облаке и проверка, что из этого ещё есть |
| `image` | образы ВМ: ОС и продукты маркетплейса — поиск по имени, карточка с UUID; свой образ из диска (`image create`) |
| `marketplace` | витрина: ОС, продукты маркетплейса и плагины Kubernetes одним списком, с командой развёртывания каждого (только чтение) |
| `k8s` | кластеры Managed Kubernetes, node pool'ы, плагины (каталог, версии, установка), kubeconfig, `kubectl`/`helm` |
| `pg`, `kafka`, `redis` | кластеры PostgreSQL (базы, пользователи, бэкапы), Kafka и Redis |
| `s3` | бакеты и объекты Object Storage |
| `secret`, `cert` | Secret Manager; TLS-сертификаты Certificate Manager, в том числе Let's Encrypt |
| `dns`, `lb`, `tg`, `snat` | зоны и записи DNS, балансировщики нагрузки и их группы целей, SNAT-шлюзы |
| `ar`, `ca` | реестры Artifact Registry; приложения Container Apps |
| `stack` | стек ресурсов по одному манифесту: план с ценой, применение, ход, удаление |
| `billing`, `audit`, `metrics`, `iam`, `org` | баланс, потребление и FinOps; журнал аудита; метрики мониторинга; сервисные аккаунты; квоты (только чтение) |
| `tools list` / `describe` / `call` | любой инструмент MCP-сервера (их более 150) по имени, с аргументами `--arg` |
| `deploy`, `status`, `logs`, `verify`, `destroy` | сценарий «compose → ВМ» |
| `configure`, `whoami`, `doctor` | профили, проверка ключа и окружения |
| `mcp` | MCP-сервер для агентов |

Полная справка по всем командам и флагам — [docs/commands.md](docs/commands.md)
(генерируется из бинаря).

## Язык

CLI говорит по-русски: справка, ход выполнения, превью, ошибки и подсказки.
По-английски — с переменной `EVO_LANG=en`:

```sh
EVO_LANG=en evo deploy --help
```

Команды, флаги, коды ошибок (`AUTH_FAILED`), коды выхода и ключи JSON — одни и
те же в обоих языках; в JSON-ошибке символьный код — в поле `reason`.
MCP-сервер (`evo mcp`) всегда отвечает по-английски: описания инструментов и
ответы читает агент. Справка команд и флагов всех деревьев (`vm`, `disk`,
`image`, `vpc`, `k8s`, `pg`, `s3`, `secret` и другие) и описания всех
инструментов в `evo tools list` и `evo tools describe` — по-русски; с
`EVO_LANG=en` — те же английские описания, что видит агент.

## Документация

| | |
|---|---|
| [docs/guide.md](docs/guide.md) | **начните отсюда**: установка, ключ, первые команды, deploy, агент, ограничения |
| [docs/install.md](docs/install.md) | установка на Linux, macOS, Windows; проверка подписи; kubectl/helm |
| [docs/auth.md](docs/auth.md) | сервисный аккаунт и ключ, роли, профили, все переменные окружения, что хранится на диске, ротация ключа |
| [docs/mcp.md](docs/mcp.md) | MCP по stdio и HTTP, конфиги Claude Code и Cursor, Docker-образ |
| [docs/agent-setup.md](docs/agent-setup.md) | подключить evo к агенту одной вставкой: промпт для агента |
| [docs/commands.md](docs/commands.md) | справка по всем командам; у команд без инструмента MCP — пометка «Локальная команда» с причиной |
| [docs/tools.md](docs/tools.md) | каталог всех инструментов MCP и `evo tools`: группа, команда CLI, меняет ли, обязательные аргументы, описание по-английски и по-русски |
| [docs/exit-codes.md](docs/exit-codes.md) | коды выхода и формат ошибок `--json` |
| [docs/troubleshooting.md](docs/troubleshooting.md) | типовые ошибки и что приложить к обращению |
| [docs/journal.md](docs/journal.md) | журнал сессии: `evo diag on/status/export`, что записывается и чего нет |

## Поддержка

Ошибки, идеи, неудобства и вопросы — в
[Issues](https://github.com/shatim-ops/evo-cli/issues/new/choose) этого
репозитория, по форме. Приложите `evo version` и `evo doctor` — подробнее в
[docs/troubleshooting.md](docs/troubleshooting.md#обращение-в-поддержку).
Репозиторий публичный: в выводе замените ID проектов и ресурсов, IP, Key ID и
имена ресурсов на `<uuid>`, `<ip>`, `<имя>`; ключи не вставляйте никогда.

## Сборка из исходников

```sh
go build -o bin/evo ./cmd/evo
gofmt -l . && go vet ./... && go test -race ./... && govulncheck ./...
```

Нужен Go из `go.mod`. `GORACE=atexit_sleep_ms=0` ускоряет `go test -race`
в несколько раз: без неё race-рантайм ждёт секунду на выходе каждого пакета.
CI гоняет то же на Linux, macOS и Windows
(`.github/workflows/ci.yml`). После изменения команд, флагов или инструментов
обновите справку: `go test ./internal/cli -run 'TestCommandsDoc|TestToolsDoc|TestAgentSkillDoc|TestParityInventory' -update-docs`
(`docs/commands.md`, `docs/tools.md`, правила для агента `docs/agent-skill.md` и инвентаризация паритета CLI ↔ MCP
генерируются, CI проверяет, что они актуальны).

## Лицензия

Apache-2.0 (см. `LICENSE` и `NOTICE`). Правообладатель — ООО «Облачные
технологии» (Cloud.ru).
