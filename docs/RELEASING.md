# Выпуск релиза

Версии — SemVer, тег `vMAJOR.MINOR.PATCH[-rc.N]`. Первый публичный — `v1.0.0-rc.1`.
**minor** — новые команды и инструменты; **patch** — исправления;
ломающие изменения CLI (команды, флаги, коды возврата, формат `--json`) — только в **major**.
Совместимость со старым именем `cloudru-vm` (alias бинаря, `.cloudru-vm.yaml`,
каталоги `.cloudru-vm/`) сохраняется до v2.0 и удаляется вместе с ней — см.
[docs/rename.md](rename.md). (До v1.0 было объявлено удаление в v1.1; решение
владельца от 20.10.2026 — держать до v2.0.)

### Ломающее изменение в minor или patch: когда можно

По умолчанию ломающее изменение ждёт major. В minor или patch его можно
выпустить, только если выполнены **все** условия ниже:

1. **Причина — дефект, а не улучшение.** Нынешнее поведение — одно из
   двух. Первое: дыра в безопасности или в согласии, то есть деньги
   тратятся, данные удаляются или секрет раскрывается без явного согласия
   человека. Второе: ошибка, из-за которой результат неверен, а скрипт
   этого не видит (например, урезанный список с кодом 0 или чужой ресурс
   под тем же именем). Отказ в обслуживании сервера MCP — исчерпание его
   памяти или потоков одним клиентом — приравнен к дыре в безопасности:
   сервер с токеном у нескольких агентов падает для всех.
2. **Ждать major — значит оставить пользователей под риском.** Дефект
   задевает текущее использование, а не гипотетическое, и обходного пути
   без изменения evo нет.
3. **Изменение минимально.** Меняется ровно то, что закрывает дефект.
   Переименования, приведение форматов к единому виду, косметика и
   удобство ждут major, даже если идут в том же PR.
4. **Переход на новую версию — одна понятная правка.** Например, добавить
   `--yes` или сравнивать `reason` с другим значением. Если для перехода
   нужно переписывать логику скрипта, изменение ждёт major.
5. **Оформлено так:**
   - раздел «Миграция» первым в версии CHANGELOG, отдельный пункт на каждое
     изменение: было → стало → что поменять;
   - запись в `docs/internal/standalone/DECISIONS.md` с решением владельца;
   - упоминание в README («Что сейчас можно») и в анонсе релиза.

Если хотя бы одно условие не выполнено, изменение ждёт major. Старое
поведение можно сохранить до major за флагом или с предупреждением в
stderr, если это не оставляет дефект открытым.

Ломающие изменения, выпущенные по этому правилу:

| Версия | Что | Основание |
|---|---|---|
| 1.1.0 | коды выхода, `reason` и формат ответов: 404 на диск — `NOT_FOUND`, а не `VM_NOT_FOUND`; неполный список — ошибка, а не короткий список; `secret value` без подтверждения не печатает значение и др. | условия 1–5; раздел «Миграция» 1.1.0 в [CHANGELOG.md](../CHANGELOG.md) |
| 1.2.0 | повторный `evo deploy`, который обновляет существующую ВМ, без терминала и без `--yes` — код 3, а не 0 | дыра в согласии, расхождение с MCP `deploy`; условия 1–5; DECISIONS D13, `docs/internal/cli-mcp-parity/spec.md` §8 Q1 |
| 1.2.0 | MCP `provision` и `deploy` (и `evo tools call` с ними) отклоняют образ, который есть в каталоге, но недоступен проекту, уже на превью — `NOT_FOUND`, в `evo tools call` код 4, а не 3 | отказ приходил после согласия, расхождение с превью `evo vm create`; условия 1–5; DECISIONS D13, `docs/internal/cli-mcp-parity/spec.md` §8 Q13 |
| 1.2.1 | `evo vm create`, `evo tools call provision` и MCP `provision` без зоны, образа или проекта отказывают до превью: без зоны — `CONFIG_INVALID`, код 2 (было 3 без `--yes`, 1 с ним), без образа — `USAGE`, код 1 (было 3 без `--yes`), без проекта — `CONFIG_INVALID`, код 2 (было 3 без `--yes`); в MCP — ошибка вместо `confirmation_required` | согласие спрашивалось на вызов, который не мог пройти (догфуд 1.2.0); условия 1–5; DECISIONS D15 |
| 1.2.2 | MCP-сервер с `--allow-project`: `billing_balance` — `CONFIG_INVALID` вместо баланса договора, в `billing_finops` баланс `null` | раскрытие баланса всей организации серверу, ограниченному проектом (догфуд №5); условия 1–5; DECISIONS D18 |
| 1.2.2 | `evo s3 put`/`rm` и MCP `s3_put`/`s3_rm` с именем бакета, которое S3 не примет, — `USAGE`, код 1, до превью (было: код 3 без `--yes`, после согласия — ошибка клиента S3) | согласие спрашивалось на вызов, который не мог пройти (как D15); условия 1–5; DECISIONS D19 |
| 1.2.3 | `evo snat create` и MCP `snat_create` с занятым именем — `USAGE`, код 1, `existing_id`, до согласия (было: с `--yes` код 0 и второй платный шлюз, без `--yes` код 3); превью без ключа или проекта — код 2 | повтор создавал второй платный шлюз (матрица сбоев 6.1); условия 1–5; DECISIONS D20 |
| 1.2.3 | `evo k8s create`, `evo lb create` и MCP `k8s_create`, `lb_create` с занятым именем — `USAGE`, код 1, `existing_id`, до согласия (было: с `--yes` у `k8s_create` код 0 и второй платный кластер, у `lb_create` код 5 после согласия — 409 облака; без `--yes` код 3); превью `k8s_create` без ключа или проекта — код 2 | повтор `k8s_create` мог создать второй платный кластер; `lb_create` спрашивал согласие на вызов, который не пройдёт; условия 1–5; DECISIONS D21 |
| 1.3.0 | `evo vpc create` и MCP `vpc_create` с занятым именем — `USAGE`, код 1, `existing_id`, до согласия (было: с `--yes` код 0 и вторая VPC, без `--yes` код 3); превью без ключа или проекта — код 2 | две VPC с одним именем: поиск по имени после потерянного ответа (`lostCreate`) называет не ту (матрица сбоев 6.1); условия 1–5; DECISIONS D23 |
| 1.3.0 | MCP по HTTP: тело запроса больше 4 МБ — `413` (было 16 МБ, как по stdio); `s3_put` файла больше ~3 МБ по HTTP не проходит | отказ в обслуживании (условие 1): 32 вызова × 16 МБ — до 512 МБ одних тел; условия 1–5; DECISIONS D24, строка H12 в `docs/mcp.md` |
| 1.3.0 | создание с ответом без id — `API_ERROR`, код 5 (было: код 0 с пустым id); с потерянным ответом — код 0 с id ресурса, если он найден по имени (было: ошибка обрыва): `evo kafka create`, `evo redis create`, `evo pg create`, `evo ar create`, `evo snat create`, `evo ca deploy`, `evo disk create`, `evo dns zone-create`, `evo secret create`, `evo vpc create`, `evo k8s create`, `evo lb create`, `evo k8s add-nodepool`, `evo pg backup-create`, `evo tg create`, `evo vpc route-create`, `evo dns record-create`, `evo cert issue-le`, `evo cert import`, `evo image create` и MCP `kafka_create`, `redis_create`, `pg_create`, `ar_create`, `snat_create`, `ca_deploy`, `disk_create`, `dns_zone_create`, `secret_create`, `vpc_create`, `k8s_create`, `lb_create`, `k8s_add_nodepool`, `pg_backup_create`, `tg_create`, `vpc_route_create`, `dns_record_create`, `cert_issue_le`, `cert_import`, `image_create` | оплачиваемый ресурс оставался неназванным (матрица сбоев 6.1); условия 1–5; DECISIONS D25 |
| 1.3.0 | повторное создание с занятым именем — `USAGE`, код 1, `existing_id` (было: код 0 и второй объект): `evo k8s add-nodepool`, `evo pg backup-create`, `evo tg create`, `evo vpc route-create` — до согласия, превью без ключа или проекта — код 2; `evo dns record-create`, `evo cert issue-le`, `evo cert import` — после согласия; MCP `k8s_add_nodepool`, `pg_backup_create`, `tg_create`, `vpc_route_create`, `dns_record_create`, `cert_issue_le`, `cert_import` | повтор после потерянного ответа создавал второй объект, вторая группа узлов — платные узлы (матрица сбоев 6.1); условия 1–5; DECISIONS D28 |
| 1.3.0 | повторное удаление ресурса, которого нет, — код 0, `status: already_deleted`, `existed: false`, без вопроса о согласии (было: `NOT_FOUND`/`VM_NOT_FOUND`, код 4, у многих после согласия; `evo vpc fip-release --ip-address` с адресом, которого нет, — `USAGE`, код 1): `evo vm delete`, `evo disk delete`, `evo image delete`, `evo vpc fip-release`, `evo snat delete`, `evo vpc delete`, `evo vpc route-delete`, `evo k8s delete`, `evo pg delete`, `evo pg db-delete`, `evo pg user-delete`, `evo kafka delete`, `evo redis delete`, `evo lb delete`, `evo tg delete`, `evo dns zone-delete`, `evo dns record-delete`, `evo cert delete`, `evo ar delete`, `evo ca delete`, `evo secret delete`, `evo s3 rm`, `evo s3 bucket-delete` и MCP `destroy`, `disk_delete`, `image_delete`, `release_floating_ip`, `snat_delete`, `vpc_delete`, `vpc_route_delete`, `k8s_delete`, `pg_delete`, `pg_db_delete`, `pg_user_delete`, `kafka_delete`, `redis_delete`, `lb_delete`, `tg_delete`, `dns_zone_delete`, `dns_record_delete`, `cert_delete`, `ar_delete`, `ca_delete`, `secret_delete`, `s3_rm`, `s3_bucket_delete`; значение не той формы (не UUID там, где спецификация требует UUID) — `USAGE`, код 1; превью `evo disk delete`, `evo image delete`, `evo vpc fip-release`, `evo vpc route-delete`, `evo pg db-delete`, `evo pg user-delete`, `evo cert delete`, `evo ca delete`, `evo secret delete`, `evo s3 rm`, `evo s3 bucket-delete`, `evo dns zone-delete` и `evo dns record-delete` с `--type` читают облако — без ключа или проекта код 2 | повтор безопасен (`CLAUDE.md` §1): повтор после потерянного ответа и teardown после частичного удаления падали на уже удалённом; согласие спрашивалось на удаление того, чего нет; условия 1–5; DECISIONS D26 |
| 1.3.0 | `evo ar create` с занятым именем, `evo k8s create` с планом, который не разрешается (конфигурация, зона, подсеть, сервисный аккаунт), `evo k8s create` и `evo k8s add-nodepool` с явным flavor с GPU или не из каталога, `evo k8s add-nodepool`, которому не разрешаются зона кластера, подсеть узлов или группа безопасности, и MCP `ar_create`, `k8s_create`, `k8s_add_nodepool` — `USAGE`, код 1, или `CONFIG_INVALID`, код 2 (кластер, которого нет, — `NOT_FOUND`, код 4), до согласия (было: код 3 без `--yes`, отказ после «да»); превью `ar_create` без ключа или проекта — код 2 | согласие на вызов, который не пройдёт, и на кластер с невидимым flavor (FB123-4…7); условия 1–5; DECISIONS D29 |
| 1.3.0 | имя нового ресурса с пробелом по краям, пустое после обрезки, с управляющим символом или длиннее 255 символов — `USAGE`, код 1, до облака (было: код 0 и ресурс с таким именем): `evo ar create`, `evo cert import`, `evo cert issue-le`, `evo dns record-create`, `evo dns zone-create`, `evo k8s add-nodepool`, `evo kafka create`, `evo lb create`, `evo pg backup-create`, `evo pg db-create`, `evo pg user-create`, `evo redis create`, `evo tg create` и MCP `ar_create`, `cert_import`, `cert_issue_le`, `dns_record_create`, `dns_zone_create`, `k8s_add_nodepool`, `kafka_create`, `lb_create`, `pg_backup_create`, `pg_db_create`, `pg_user_create`, `redis_create`, `tg_create` | `"web "` проходило мимо занятого `"web"` и создавало второй платный ресурс (Cursor 1.2.3); условия 1–5; DECISIONS D30 |
| 1.3.0 | `evo deploy --dry-run` без ключа — превью, код 0 (было: `AUTH_REQUIRED`, код 2); сервер `evo mcp --allow-project`: `vm_get` с именем ВМ в `vm_id` находит её (было: `NOT_FOUND`), ошибка настройки сервера при проверке ресурса — своя (было: `NOT_FOUND`); `evo vpc fip-release` (MCP `release_floating_ip`) с адресом шлюза SNAT или занятым ВМ — `USAGE`, код 1, до согласия (было: код 3 без `--yes`, отказ после «да») | ошибка настройки пряталась под «нет ресурса» (FB121-2, FB121-5); dry run требовал ключ, чтобы посмотреть (REL12-7); согласие на вызов, который не пройдёт (A6); условия 1–5; DECISIONS D31 |
| 1.3.0 | MCP по HTTP на сервере без `kubectl`/`helm` (H1): `k8s_kubectl`, `k8s_apply`, `k8s_helm` с аргументом, которого инструмент не принимает, неверного типа или вне enum — `reason` `USAGE` (было: `CONFIG_INVALID`, «kubectl is not installed») | агент получал неверную причину отказа (G13-1); любой порядок, закрывающий G13-1, меняет `reason` хотя бы одного сочетания — выбран минимальный; условия 1–5; DECISIONS D33 |
| 1.3.0 | значение перечисления (`enum`) с пробелами по краям — принимается, код 0 (было: `USAGE`, код 1, у всех инструментов, кроме `image_list` и `marketplace_list`) | расширение: одна проверка перечислений в `CheckArgs`, как уже принимали `image_list` и `marketplace_list`; прежде рабочий вызов не меняется; условия 1–5; DECISIONS D33 |
| 1.3.0 | id не той формы (не UUID) при удалении — `USAGE`, код 1, до облака (было: `API_ERROR`, код 5, или `already_deleted`, код 0, если облако отвечало 404): `evo ar delete`, `evo cert delete`, `evo dns record-delete`, `evo dns zone-delete`, `evo k8s delete`, `evo kafka delete`, `evo lb delete`, `evo pg delete`, `evo pg db-delete`, `evo pg user-delete`, `evo redis delete`, `evo tg delete`, `evo vpc delete`, `evo vpc route-delete` и MCP `ar_delete`, `cert_delete`, `dns_record_delete`, `dns_zone_delete`, `k8s_delete`, `kafka_delete`, `lb_delete`, `pg_delete`, `pg_db_delete`, `pg_user_delete`, `redis_delete`, `tg_delete`, `vpc_delete`, `vpc_route_delete`; `evo kafka create --storage-gib` и `evo redis create --storage-gb` меньше 1, `evo dns record-create --ttl` меньше 0, `evo vpc open-ports --cidr` и `evo vpc route-create --subnet` не CIDR, MCP `kafka_create`, `redis_create`, `dns_record_create`, `open_ports`, `vpc_route_create` — `USAGE`, код 1, до превью (было: код 3 без `--yes`, после «да» — код 5) | опечатка в id читалась как успешное удаление (G13-22), согласие спрашивалось на вызов, который не пройдёт (G13-3); условия 1–5; DECISIONS D36 |
| 1.3.0 | ответ API со словами «not found» в тексте при статусе 429 — `API_RATE_LIMITED`, код 5, при 403, 409 и 5xx — `API_ERROR`, код 5 (было: `NOT_FOUND`, код 4, при любом статусе); 404, а также 400, 422 и 499 со словами «not found» — по-прежнему `NOT_FOUND`; ответ 5xx на удаление больше не `already_deleted` | агент получал «нет такого ресурса» на отказ зоны по ёмкости (429 `ResourceExhausted` у `pg_create`, живой cloud-e2e 24.10) и неверно читал сбой удаления как успех; условия 1–5; DECISIONS D26 |
| 1.3.0 | `evo vm create`, `evo tools call provision`/`deploy` и MCP `provision`, `deploy` в зоне, где у проекта нет подсети или группы безопасности, — `CONFIG_INVALID`, код 2; `evo disk resize` и MCP `disk_resize` с размером не больше текущего — `USAGE`, код 1; `evo vpc open-ports` и MCP `open_ports` с группой безопасности, которой нет, — `NOT_FOUND`, код 4, с именем нескольких групп — `USAGE`, код 1 (было: первая из списка); всё до согласия (было: код 3 без `--yes`, отказ после «да»); превью `evo disk resize` и `evo vpc open-ports` без ключа или проекта — код 2 | согласие спрашивалось на вызов, который не пройдёт (G13-3, G13-23); условия 1–5; DECISIONS D35 |
| 1.3.0 | `evo stack plan` и MCP `stack_plan` с бакетом `s3[i].bucket`, которого нет в проекте, — `NOT_FOUND`, код 4, задание не создаётся (было: код 0, `stack_apply` падал на шаге s3 после созданных шагов); манифест с объектом S3 без ключей S3 — `CONFIG_INVALID`, код 2, уже на `stack_plan` (было: код 0) | согласие на стек, который не может завершиться, и оплаченные шаги до сбоя (G13-13); условия 1–5; DECISIONS D35 |
| 1.3.0 | `evo kafka create --storage-gib`, `evo redis create --storage-gb`, `evo pg create --storage-gb` меньше минимума спецификации, `evo s3 bucket-delete` бакета с объектами — `USAGE`, код 1; `evo cert private-key` с сертификатом, `evo dns record-create` с зоной, `evo vpc fip-attach` с адресом или ВМ, которых нет, — `NOT_FOUND`, код 4; `evo dns record-create` с занятыми именем и типом — `USAGE`, код 1, `existing_id`; `evo vpc fip-attach` с занятым адресом или к ВМ, у которой уже есть floating IP, — `USAGE`, код 1 (адрес уже этой ВМ — `already_attached`, код 0, FB130-1); всё до согласия (было: код 3 без `--yes`, отказ после «да»); превью `evo cert private-key`, `evo dns record-create`, `evo vpc fip-attach` без ключа или проекта — код 2; MCP `kafka_create`, `redis_create`, `pg_create`, `s3_bucket_delete`, `cert_private_key`, `dns_record_create`, `fip_attach` | согласие спрашивалось на вызов, который не пройдёт (G13-3, поздние отказы W8); условия 1–5; DECISIONS D35 |
| 1.3.0 | `evo tools call destroy` без `--yes` в каталоге без развёртывания — код 0, `status: none` (было: код 3, `confirmation_required`); MCP `destroy` — то же без вопроса | согласие спрашивалось на удаление того, чего нет; ответ — как у `evo destroy` с v1.0; условия 1–5; DECISIONS D35 (W5) |
| 1.3.0 | `--json` `evo stack status`/`stack destroy` (MCP `stack_status`, `stack_destroy`): в `outputs` — id/путь созданного вместо `"ok"`, в `deleted`/`failed` — ключ шага вместо типа, шаг без id — `error` вместо `done` | `"ok"` вместо id оставлял платный SNAT-шлюз неудалённым (G13-14, критично); условия 1–5 |
| 1.3.1 | создание, которое API отклонил статусом 4xx, — ошибка с `reason` по статусу, код 4 или 5 (было: если одноимённый ресурс есть в списке — код 0, `status: creating` с его id, «exists and is billed»): `evo secret create` и остальные 21 команда создания из строки 1.3.0 о потерянном ответе, те же инструменты MCP | дубль читался как успех, скрипт не видел ошибки (G130-15, живой прогон Grok 1.3.0); условия 1–5; DECISIONS D42 |
| 1.3.1 | `evo vm create`, `evo tools call provision`, MCP `provision` с образом, которого нет в каталоге, — `NOT_FOUND`, код 4, до превью (было: превью с ценой, код 3 без `--yes`, отказ после согласия); несколько образов под именем — `USAGE`, код 1, `candidates` (было: `NOT_FOUND` после согласия); `subnet_id` не из проекта или другой зоны — `CONFIG_INVALID`, код 2, до превью (было: после согласия); превью `deploy` с образом, которого нет, — тот же отказ | превью с ценой у вызова, который заведомо упадёт, — дыра в согласии (D35; G130-02, G130-27, живой прогон Grok 1.3.0, 3 из 3); условия 1–5; DECISIONS D39 |
| 1.3.1 | `evo dns record-get`/`record-delete`, MCP `dns_record_get`/`dns_record_delete`: 400 DNS API на id записи (NET-15) — «записи нет»: без `type` запись ищется в приватном API; записи нет — `NOT_FOUND`, код 4 (get), `already_deleted`, код 0, без вопроса (delete) (было: `API_ERROR`, код 5, delete — после согласия) | запись приватной зоны без `type` не читалась и не удалялась, удаление спрашивало согласие на заведомо невыполнимое (G130-07, G13-31); условия 1–5; DECISIONS D40 |
| 1.3.1 | `evo pg delete`, `evo kafka delete`, `evo redis delete` (MCP `pg_delete`, `kafka_delete`, `redis_delete`) кластера, который читается в `ERASED`/`DELETED`, — код 0, `status: already_deleted`, без вопроса; та же ветка — в общем плане удаления `ar`, `k8s`, `lb`, `tg`, `snat`, `vpc` (было: код 3 без `--yes`, с `--yes` — `API_ERROR`, код 5, 500 `FailedPrecondition`) | повторное удаление удалённого кластера падало, и подсказка ложно говорила «ещё создаётся» (живой прогон Grok 1.3.0, N1); условия 1–5; DECISIONS D44 |
| 1.3.1 | `evo stack plan`/MCP `stack_plan` с ключом S3, по которому объект уже есть, или с путём секрета, который есть или принадлежит другому стеку, — `USAGE`, код 1 (было: план проходил, стек перезаписывал и удалял чужое); отвергнутый облаком шаг (`USAGE`, `NOT_FOUND`, 4xx) — `status: error` с первой попытки (было: повтор до 4 раз, `pending`, присвоение одноимённого ресурса); `stack_destroy` уже удалённого задания без незавершённых удалений, без согласия — `already_destroyed`, код 0 (было: превью, код 3); `details`/`attempts` в `stack_status` | стек удалял то, что не создавал (ось 3 CLAUDE.md §6; G130-03, -24), и висел без причины (G130-04); условия 1–5; DECISIONS D41 |
| 1.3.1 | `evo mcp --http` на адресе не-loopback (`:8080`, `0.0.0.0`, внешний IP) с `MCP_BEARER_TOKEN` короче 32 символов — `CONFIG_INVALID`, код 2, сервер не стартует (было: предупреждение в лог и старт); на loopback — как раньше, предупреждение | сервер, который видит вся сеть и который управляет облаком, охранял перебираемый токен (#373, безопасность); условия 1–5; DECISIONS D45 |
| 1.4.0 | MCP `stack_destroy` с `confirmed=true` задания в `destroyed` без незавершённых удалений — `status: already_destroyed` без разбора (было: разбор заново, `destroyed`); `evo stack apply`/MCP `stack_apply` без согласия: задания нет — `NOT_FOUND`, код 4, удалено — `USAGE`, код 1, до вопроса (было: превью, код 3, отказ после согласия) | CLI `--yes` и MCP `confirmed=true` отвечали по-разному (§1), превью платного вызова, который заведомо упадёт (ось 1 §6, D35); инварианты «Процесса» #405; условия 1–5; DECISIONS D47 |
| 1.4.1 | MCP `deploy` и `evo tools call deploy` нового развёртывания без образа, проекта или compose-файла, а без зоны — когда подсеть выбрать нельзя, отказывают до вопроса: `CONFIG_INVALID`, код 2, `missing` (`image`, `region`), без compose-файла — `COMPOSE_NOT_FOUND`, код 1 (было: превью с ценой и `confirmation_required`, код 3 без `--yes`, отказ после согласия) | согласие спрашивалось на вызов, который не мог пройти (живой прогон Grok 1.4.0, G140-1, G140-2); условия 1–5; DECISIONS D48 |
| 1.5.0 | `evo disk create`, `evo image create` (свой образ, `type=private`), `evo dns zone-create`, `evo secret create` и MCP `disk_create`, `image_create`, `dns_zone_create`, `secret_create` с именем (путём секрета), занятым до вызова, — `USAGE`, код 1, `existing_id`, до вопроса (было: диск, образ, зона — второй ресурс, код 0, без `--yes` — код 3; секрет — согласие, затем 409, `API_ERROR`, код 5); превью `image_create`, `dns_zone_create`, `secret_create` без ключа или проекта — код 2 (было: код 3); список, который не читается, отказывает create | второй платный ресурс с тем же именем и чужой ресурс, названный своим при потерянном ответе (ось 3 §6, «ресурс был до нас»); условия 1–5; DECISIONS D49 |
| 1.5.0 | `evo vm create --flavor`, `evo deploy --flavor`, `evo tools call provision`/`deploy` и MCP `provision`, `deploy` с flavor, которого нет в каталоге, — `NOT_FOUND`, код 4, до вопроса, ошибка называет доступные flavor (было: превью с ценой, без `--yes` — код 3, отказ после согласия; у `deploy` — `CONFIG_INVALID`, код 2) | превью с ценой у заведомо невыполнимого вызова — дыра в согласии (D35; догфуд 28.10); условия 1–5; DECISIONS D50 |
| 1.5.0 | `evo vpc open-ports`, MCP `open_ports` и открытие портов `evo deploy`: «уже открыто» — только если правило того же протокола пускает порт из запрошенного источника или шире (было: любое правило того же протокола и порта, откуда бы оно ни пускало); правило шире запроса — `already_open_wider` без дубля; правило без источника — как раньше; `reason` и коды выхода не меняются | `status: ok` при сервисе, недоступном из интернета (ложный успех, аудит Fable FB15-16); условия 1–5; DECISIONS D52 |
| 1.6.0 | `evo disk attach`, `evo disk detach`, `evo disk resize` и MCP `disk_attach`, `disk_detach`, `disk_resize` с диском в `attaching`, `detaching`, `extending`, `creating`, который не устоялся за 30 с, — `USAGE`, код 1, до вопроса, ошибка называет состояние (было: вопрос о согласии, без `--yes` код 3, после «да» — `API_ERROR`, код 5); превью `disk_attach` и `disk_detach` без ключа — код 2, с ВМ или диском, которых нет, — `NOT_FOUND`, код 4 (было: код 3 без `--yes`, ошибка — после согласия) | согласие спрашивалось на вызов, который не мог пройти (cloud-e2e кандидата 1.5, run 142, #521); условия 1–5; DECISIONS D53 |
| 1.6.0 | `evo pg create`, `evo kafka create`, `evo redis create`, `evo k8s create`, `evo k8s plan` и MCP `pg_create`, `kafka_create`, `redis_create`, `k8s_create`, `k8s_plan` с версией не из списка каталога, DBaaS — с `subnet_id` не из подсетей проекта, — `NOT_FOUND`, код 4, до вопроса (было: вопрос о согласии, без `--yes` код 3, после «да» — отказ платформы); `evo snat create` и MCP `snat_create` в зоне, где у проекта уже есть шлюз SNAT, — `USAGE`, код 1, `existing_id`, до вопроса (было: код 3 без `--yes`, после «да» — 422, `API_ERROR`, код 5) | согласие спрашивалось на вызов, который не мог пройти (аудит «слепые зоны» 1.5, FB15-17, 38, 42); условия 1–5; DECISIONS D54 |
| 1.6.0 | `evo disk create`, `evo snat create`, `evo image create` и MCP `disk_create`, `snat_create`, `image_create` с зоной из настроек (`CLOUDRU_REGION`, `--region`), имени которой нет в списке зон, — `USAGE`, код 1, до вопроса, с перечнем зон в подсказке (было: имя уходило в `availability_zone_id`, вопрос о согласии — без `--yes` код 3, отказ платформы после «да» — `API_ERROR`, код 5); существующее имя зоны теперь работает | согласие спрашивалось на вызов, который не мог пройти (аудит `cli-ids-1.6.md`, P-Z1; класс D15, D50); условия 1–5; DECISIONS D58 |
| 1.6.0 | `evo disk delete` и MCP `disk_delete` диска, который ещё подключён к ВМ (загрузочный или обычный), — `USAGE`, код 1, до вопроса; подсказка называет ВМ и путь (`evo vm delete` для загрузочного, `evo disk detach` для обычного) (было: вопрос о согласии — без `--yes` код 3, после «да» 422 платформы — `API_ERROR`, код 5) | согласие спрашивалось на вызов, который не мог пройти (финал Grok rc.1); условия 1–5; DECISIONS D59 |
| 1.6.0 | `evo vm create`/`provision`, `evo pg create`, `evo kafka create`, `evo redis create`, `evo k8s create`, `evo k8s plan`, `evo lb create`, `evo k8s add-nodepool` и MCP тех же инструментов с именем подсети или группы безопасности, которое носят два объекта проекта, — `USAGE`, код 1, до вопроса, ошибка называет их id (было: отказ обработчика — `CONFIG_INVALID` или `NOT_FOUND` — или, у группы `k8s_add_nodepool`, вопрос о согласии и отказ платформы); однозначное имя теперь работает | ввод по имени (аудит `cli-ids-1.6.md`, §4); условия 1–5; DECISIONS D57 |
| 1.6.0 | удаление ресурса, который ещё создаётся (`DEPLOYING`, `CREATING`, `PROVISIONING`): `evo pg delete`, `evo kafka delete`, `evo redis delete`, `evo snat delete`, `evo vpc fip-release` и остальные удаления, которые читают ресурс до вопроса, и те же инструменты MCP — `USAGE`, код 1, до вопроса, ответ называет состояние и «дождитесь» (было: превью с предупреждением, вопрос — без `--yes` код 3, после «да» — отказ платформы, `API_ERROR`, код 5); ресурс, который Cloud.ru уже удаляет (`DELETING`, `ERASING`), — `status: deleting`, код 0, без вопроса и без DELETE (было: вопрос — без `--yes` код 3) | согласие спрашивалось на вызов, который не мог пройти (агентный аудит rc.1, G130-19; DB-17, DB-19, NET-11); условия 1–5; DECISIONS D61 |
| 1.6.0 | `evo deploy` и MCP `deploy` с compose-файлом, отличным от того, с которым работает развёртывание каталога (путь записан в state с 1.6), — `USAGE`, код 1, до вопроса, ошибка называет оба пути (было: вопрос, затем выкат чужого compose на ВМ развёртывания); `deploy` рядом с ВМ `evo vm create` создаёт свою ВМ, а не обновляет её | выкат не того проекта на работающую ВМ (агентный аудит rc.1, Ц-27, Ц-30); условия 1–5; DECISIONS D62 |
| 1.6.0 | `evo stack plan` и MCP `stack_plan` с манифестом, где `dns.target` — `lb` (или не задан: по умолчанию `lb`) и у `nlb` нет `external: true`, — `USAGE`, код 1, до вопроса, задание не создаётся, подсказка — `nlb.external: true` (было: план создавался, стек — с внутренним балансировщиком и записью DNS на недоступный из интернета адрес) | ложный успех: стек «готов», сервис снаружи не открывается (аудит «слепые зоны» 1.5, FB15-47); условия 1–5; DECISIONS D64 |
| 1.6.0 | удаления и чтения через API Cloud.ru (кроме Object Storage) в CLI и MCP, когда 404 написал не сервис — пустое тело, HTML, текст, `{"error_msg"}` шлюза, ошибка маршрута grpc-gateway (`code: 5`, `Not Found`), — `API_ERROR`, код 5, с подсказкой «адрес, а не ресурс» (было: удаление — `status: already_deleted`, код 0; чтение — `NOT_FOUND`, код 4) | ложное «удалено» при живом и оплачиваемом ресурсе (E1, FB13-3; ось 3); условия 1–5; DECISIONS D63 |
| 1.6.0 | `evo dns zone-create --type private` и MCP `dns_zone_create` с `type=private` в проекте без VPC по умолчанию и без `vpc_id` — `USAGE`, код 1, до вопроса (было: зона создавалась без привязки к VPC, код 0); в выбранной VPC нет DNS-сервера Evolution DNS — `USAGE`, код 1, до вопроса, подсказка создать DNS-сервер (было в 1.6.0-rc.1: вопрос, затем отказ платформы — код 13, cloud-e2e rc.1, NET-22); `vpc_id` не из проекта — `NOT_FOUND`, код 4; с VPC — зона привязана к нему (`linkedVpcIds`) | приватная зона без VPC или без DNS-сервера в ней нигде не разрешается — нерабочий ресурс (ось 4); условия 1–5; DECISIONS D65, решение владельца #597 п. 25 |
| 1.6.0 | `evo dns zone-delete` и MCP `dns_zone_delete` приватной зоны со связями (`linkedVpcIds` не пуст) — `USAGE`, код 1, до вопроса (было: код 0, `deleting`, а зона оставалась); удаление без связей ждёт свою операцию: готово — `status: deleted` (было `deleting`), ошибка операции — `API_ERROR`, код 5 | Cloud.ru не удаляет зону со связями и молча оставляет её — ложный успех удаления (ось 3); условия 1–5; DECISIONS D66 |
| 1.6.0 | `evo vm create` (`provision`), `evo deploy` и MCP `provision`, `deploy` (и с `confirmed=true`), `deploy_plan`, `stack_plan` с flavor, которого каталог не называет в зоне создания (зоны у flavor в ответе есть), — `USAGE`, код 1, до вопроса и без записи (было: превью и вопрос о согласии, код 3, затем отказ платформы; `deploy_plan` — план записывался, `deploy_apply` падал ошибкой без `reason`) | заведомо невыполнимый вызов доходил до согласия (ось 1); условия 1–5; DECISIONS D67 |
| 1.7.0 | MCP `deploy_apply`, не дождавшийся ВМ за ~45 с, — `status: creating`, код 0, с `vm_id`, `vm_status`, `plan_id`, паролем и `next_tool`/`next_args` (было: ожидание до 25 мин в вызове, обрыв клиентом); `wait_seconds` у `*_operation` больше 45 — `USAGE`, код 1, до запроса (было: до 300, больше урезалось), у `stack_status` больше 20 — `USAGE`; отменённый вызов любого инструмента — `reason` `INTERRUPTED`, в `evo tools call` код 130 (было: `API_UNREACHABLE` или `VM_PROVISION_FAILED`) | клиенты MCP обрывают вызов через 60 с, агент терял созданную ВМ и пароль (агентные прогоны M2/M0 на 1.6.0 rc.3); отмену читали как сбой сети (FB160-11); условия 1–5; DECISIONS D69, строка H14 в `docs/mcp.md` |
| 1.7.0 | MCP `destroy` и `evo tools call destroy --yes` с `confirmed=true` без `vm_id` и `name` при записанном развёртывании — `USAGE`, код 1, ничего не удаляет, `vm_id` записи — в подсказке (было: удалял развёртывание папки сервера); `evo destroy` в терминале и превью — как раньше | агент удалял то, чего не видел в превью и не называл (агентный прогон Grok на 1.6.0, G2-3); решение владельца 31.10; строка H15 в `docs/mcp.md`; DECISIONS D77 |
| 1.7.0 | MCP `provision`, не дождавшийся ВМ за ~45 с, — `status: creating`, код 0, с `vm_id`, `vm_status`, паролем и `next_tool`/`next_args` (было: ожидание до 25 мин в вызове, обрыв клиентом); повтор `provision` с тем же именем из того же каталога после обрыва, отмены или `wait=false` подхватывает ВМ своей записи `creating` и доделывает её — `status: ok`, код 0 (было: `USAGE`, код 1, «имя занято», 409) | клиенты MCP обрывают вызов через 60 с, агент терял ВМ и пароль (агентные прогоны M2/M0 на 1.6.0 rc.3); повтор вызова продолжает, второго ресурса не создаёт; DECISIONS D69, строка H14 в `docs/mcp.md` |
| 1.7.0 | MCP `destroy` по `vm_id`/`name`, чью ВМ облако не удалило за ~45 с, — `status: deleting`, код 0, с `vm_id`, `vm_status` и `next_tool`/`next_args` (было: ожидание до 2 мин, затем `status: partial`, `API_ERROR`, код 5); повтор при ВМ в `deleting` не шлёт второй DELETE и ждёт её снова; так же в CLI: `evo vm delete` ВМ в `deleting` — ожидание и удаление, код 0 (было: отказ Cloud.ru 409, `API_ERROR`, код 5) | клиенты MCP обрывают вызов через 60 с (агентные прогоны M2/M0 на 1.6.0 rc.3); Cloud.ru отвечает 409 на DELETE ВМ в `deleting` (OPS-18); DECISIONS D69, строка H14 в `docs/mcp.md` |
| 1.7.0 | MCP `deploy`, не дождавшийся ВМ, SSH или этапа на ВМ (установка Docker, `docker compose up`) за ~45 с, — `status: deploying`, код 0, с `phase` и `next_tool`/`next_args` (было: ожидание до конца в одном вызове, обрыв клиентом); этап идёт на ВМ без вызова, повтор его не запускает второй раз; CLI `evo deploy` выводит ход этапа строками его лога, а не потоком SSH | клиенты MCP обрывают вызов через 60 с (агентные прогоны M2/M0 на 1.6.0 rc.3); вариант C D69 — решение владельца 03.11; строка H14 в `docs/mcp.md` |
| 1.7.0 | MCP `k8s_helm install`/`upgrade` не ждут подов — `status: deploying`, код 0, с `next_tool: k8s_helm` и `action: status` (было: `--wait --timeout 8m`, до 9 мин в вызове); `k8s_kubectl` и `k8s_helm`, не кончившиеся к пределу вызова ~45 с, — `status: stopped_at_limit`, код 0, с выводом и следующим шагом (было: ожидание до 90 с и 9 мин, обрыв клиентом, по своему сроку — `API_UNREACHABLE`); CLI ждёт, как раньше | клиенты MCP обрывают вызов через 60 с (агентные прогоны M2/M0 на 1.6.0 rc.3); решение владельца 31.10 (#717); DECISIONS D69, строка H14 в `docs/mcp.md` |
| 1.7.0 | MCP `disk_create` с `attach_to` и `disk_attach`, чей диск к пределу вызова ~45 с ещё создаётся, — `status: creating`, код 0, с `disk_id` и `next_tool: disk_attach` (было: ожидание до 5 мин в вызове, обрыв клиентом); `disk_attach`, `disk_detach`, `disk_resize` с диском в переходном состоянии к пределу — состояние и тот же вызов, код 0, без вопроса (было: `USAGE`, код 1, через 30 с); CLI ждёт, как раньше | клиенты MCP обрывают вызов через 60 с (агентные прогоны M2/M0 на 1.6.0 rc.3); DECISIONS D69, строка H14 в `docs/mcp.md` |
| 1.7.0 | MCP `stack_apply` и `stack_status` со стеком с ВМ, чья ВМ к пределу вызова ~45 с ещё поднимается, — шаг ВМ остаётся `pending` с `details.vm` «VM … is creating», код 0, без потраченной попытки; следующий `stack_status` доделывает ВМ (было: шаг ждал ВМ в вызове минутами, обрыв клиентом); CLI ждёт, как раньше | клиенты MCP обрывают вызов через 60 с (агентные прогоны M2/M0 на 1.6.0 rc.3); аудит Fable 1.7, FB170-5; DECISIONS D69, строка H14 в `docs/mcp.md` |
| 1.7.0 | `deploy_apply` (MCP и `evo deploy apply`) с ВМ, которую не записала эта папка и которая создана до плана, — `USAGE`, код 1, с `existing_id`, ничего не меняет (было: присвоение — floating IP, порты, запись в state); `deploy_plan` и `provision` (`evo vm create`) с именем чужой ВМ — `USAGE`, код 1, до вопроса (было: вопрос, код 3, затем 409 после согласия) | агент присвоил ВМ человека с тем же именем, `destroy` её удалил бы (агентные прогоны Grok на 1.6.0, G2-1); решение владельца 31.10 (#717); DECISIONS D73 |
| 1.7.0 | `evo destroy`, MCP `destroy` (без цели и по `vm_id`/`name` записанной ВМ) и шаг ВМ `stack_destroy`: запись, чья ВМ создана раньше записи (присвоение `deploy_apply` до 1.7), — `USAGE`, код 1, до вопроса, ничего не удалено, запись сохранена (было: удаление ВМ); ВМ записи не прочитана (таймаут, 5xx) — отказ до вопроса с кодом ошибки и подсказкой повторить (кроме `VM_NOT_FOUND` и отказа ключа) | `destroy` удалил бы ВМ человека, которую evo до 1.7 присвоил по имени (агентные прогоны Grok на 1.6.0, G2-1); DECISIONS D73 |
| 1.7.0 | `evo s3 put`, `evo s3 bucket-create` и MCP `s3_put`, `s3_bucket_create` без ключей S3 — `CONFIG_INVALID`, код 2, до превью и вопроса, в том числе с `--dry-run` (было: превью и вопрос, код 3, `--dry-run` — код 0, отказ после согласия) | согласие спрашивалось на вызов, который не мог выполниться (класс D35, K1 для группы `s3_*`; агентные прогоны Grok на 1.6.0, F5a); решение владельца 31.10, #717; DECISIONS D78 |
| 1.7.0 | `evo ar delete`, `evo ca delete`, `evo dns record-delete`, `evo k8s delete`, `evo kafka delete`, `evo lb delete`, `evo tg delete`, `evo pg delete`, `evo redis delete`, `evo vpc delete` и те же инструменты MCP после согласия ждут итог своей операции до 45 с: готово — `status: deleted` (было: сразу `deleting`); ошибка операции — `API_ERROR`, код 5, с текстом платформы (было: `deleting`, код 0, а ресурс оставался); не дождались — `deleting`, код 0, с `next_tool`/`next_args`; `ca_delete` ждёт исчезновения приложения; `--wait=false` (MCP `wait=false`, у них и у `evo dns zone-delete`) — прежний мгновенный ответ `deleting` | ошибка операции удаления выглядела как ход удаления — ложный успех (ось 3; cloud-e2e run 151, D66); решение владельца 03.11; условия 1–5; DECISIONS D74 |
| 1.7.0 | MCP `*_operation` и `evo … operation`: у завершённой операции без `updated_at` нет `elapsed_sec`, есть `elapsed_note` с причиной (было: `elapsed_sec` до момента опроса, растущий с каждым чтением); без `created_at` — `elapsed_note` (поля `elapsed_sec` не было и раньше) | выдуманное значение, которого скрипт не видит (условие 1, второе); аудит Fable 1.6, FB160-4; строка плана 1.7 «Находки аудита Fable 1.6, низкие»; DECISIONS D79 |
| 1.7.0 | Каталог `skills/` со сценарными скиллами `evo-scenarios`, `evo-deploy`, `evo-vm`, `evo-postgres`, `evo-cleanup` удалён; `instructions` MCP при `initialize` больше не называют их (было: «Scenario skills … are in skills/ … follow them») | знание скиллов перенесено в описания инструментов, карточки групп и встроенный скилл `evo` (#830); граница продукта — без рецептов задачи и сценария «убери за собой» (решения владельца 30.10, 03.11); DECISIONS D68 |
| 1.7.0 | `evo stack plan` и MCP `stack_plan`: цена стека — из превью его ресурсов (ВМ — `provision`, PostgreSQL — `pg_create` или тариф, прочее — класс цены вида); у строки `cost.by_component` без цены нет `monthly_rub` (было: число своей карты стека, в том числе 0 ₽ без тарифа), есть `class`, `note`, `tariff_url`; `total_monthly_rub` — сумма строк `priced` | ложная цена, которую скрипт не видит (условие 1); условия 1–5; DECISIONS D75 |
| 1.7.0 | `evo deploy` и MCP `deploy` с именем новой ВМ (`evo-<project_name>`), которое занято ВМ не из state этой папки, — `USAGE`, код 1, с `existing_id`, до вопроса и в превью MCP, ничего не создано (было: вопрос о согласии — код 3 без `--yes`; после «да» — 409 и `CONFIG_INVALID`, код 2, с советом удалить ту ВМ) | согласие спрашивалось на вызов, который не пройдёт, и подсказка вела к удалению чужой ВМ (аудит Fable 1.7, FB170-2); условия 1–5; DECISIONS D73 |
| 1.7.0 | `evo logs`, MCP `logs` и `evo verify` для развёртывания с записью `creating`, `provisioned` или `deploying` — `DEPLOY_IN_PROGRESS`, код 1, с `deployment_status` и `next_tool: deploy`, без SSH и без проверки портов (было: `SSH_AUTH_FAILED`, `SSH_TIMEOUT` или `UNHEALTHY`, код 1) | ложная причина, которую агент без присмотра принимает за сбой ключа или сервиса (cloud-e2e rc.1); условия 1–5; DECISIONS D76 |
| 1.7.1 | MCP `deploy` (и `evo tools call deploy`), чей SSH не отвечает, после общего предела попыток ожидания (60 у новой ВМ) — `SSH_TIMEOUT`, код 1, без `next_tool`, подсказка «что дальше — решает человек» без совета удалить ВМ, запись `ssh_timeout` (было: `status: deploying`, код 0, с `next_tool: deploy` без конца — счёт попыток и время ожидания начинались заново в каждом вызове); через 5 мин ожидания ответ `deploying` несёт `warning` с причиной (исходящий 22, `nc -vz`); у записи развёртывания новое поле `ssh_wait`; CLI в одном вызове — как раньше | деньги без согласия на ожидание: ВМ оплачивается, пока агент без присмотра повторяет `deploy` без конца, и паритет с CLI (условие 1; агентный прогон 1.7.0, 3 конфигурации из 9); условия 1–5; раздел «Миграция» 1.7.1 в [CHANGELOG.md](../CHANGELOG.md); DECISIONS D80 |
| 1.8.0 | MCP `disk_attach` с диском, подключённым к другой ВМ, и `disk_detach` с ВМ, к которой диск не подключён (и `evo disk attach`/`detach`), — `USAGE`, код 1, до вопроса (было: код 3 без `--yes`, после «да» — `API_ERROR` 422, код 5) | согласие на вызов, который не пройдёт (ось 1); условия 1–5; DECISIONS D81 |
| 1.8.0 | повторный `disk_attach`/`disk_detach` на диске, уже подключённом к этой ВМ или уже отключённом, — код 0, `already_attached`/`already_detached`, без вопроса (было: код 3 без `--yes`, после «да» — код 5) | повтор не безопасен (правило 1, класс D26); условия 1–5; DECISIONS D81 |
| 1.8.0 | шаг «продолжить развёртывание» в `logs` и `verify` (`DEPLOY_IN_PROGRESS`): `next_args` записи `deploy` — с `compose_file`, `cidr` и `confirmed: true`, без нового вопроса; у записи `deploy_apply` — `next_tool: deploy_apply` с `plan_id`; у ВМ `provision` — без `next_tool` | повтор с чужими умолчаниями и не тот инструмент (неверный результат); условия 1–5; DECISIONS D82 |
| 1.8.0 | MCP `destroy` и `evo tools call destroy` без цели при нескольких записях в папке — `CONFIG_INVALID`, код 2, до вопроса (было: код 3, после «да» — код 2); `logs`, `verify`, `status` без цели берут развёртывание `deploy` | вызов, который откажет после «да», спрашивал согласие; условия 1–5; DECISIONS D83 |
| 1.8.0 | `pg_user_create` (`evo pg user-create`) с паролем без спецсимвола — `USAGE`, код 1, до превью (было: после «да» — `API_ERROR` 400, код 5) | согласие на вызов, который не пройдёт (ось 1); условия 1–5; DECISIONS D84 |
| 1.8.0 | `disk_attach`, `disk_detach`, `disk_resize`: `disk_id` не UUID — `USAGE`, код 1, по схеме до облака (было: `API_ERROR` 422, код 5, и при `--dry-run`) | отказ после облака вместо проверки до него (ось 1); условия 1–5; DECISIONS D85 |
| 1.8.0 | `disk_create` (`evo disk create`) без зоны — `CONFIG_INVALID`, код 2, `missing: ["zone"]`, до превью (было: превью с пустой зоной, код 3, после «да» — создание без зоны) | неверный результат, класс D15; условия 1–5; DECISIONS D86 |
| 1.8.0 | `deploy` со сбоем загрузки или `docker compose up` — `UPLOAD_FAILED`/`COMPOSE_FAILED`, код 1 (было: `SSH_TIMEOUT` или ошибка SSH); запись `upload_failed`/`compose_failed`; `logs` после сбоя — код 0 (было 1), `verify` — `UNHEALTHY` (было `DEPLOY_IN_PROGRESS`) | ложное «идёт» (класс D76); условия 1–5; DECISIONS D87 |
| 1.8.0 | `whoami` с отвергнутым (401) или отозванным ключом — `AUTH_FAILED`, код 2 (было 0); `evo agent setup` при ошибке ОС на файле клиента — `CONFIG_INVALID`, код 2 (было 1); MCP `provision` и `evo tools call provision` с пустым `name` — `USAGE` до превью (было: превью, код 3, ВМ с именем по умолчанию) | ошибка выглядела успехом; условия 1–5; DECISIONS D88 |
| 1.8.0 | `evo doctor` и MCP `doctor` с ключом, который IAM отвергает (отозван, истёк), — проверка `fail`, `AUTH_FAILED`, код 2 (было: `ok`, код 0), как `whoami` по D88; без кеша токена (IAM отвергает ключ при обмене) — тоже `AUTH_FAILED`, код 2 (было: `CONFIG_INVALID`, код 2) | ошибка выглядела успехом; условия 1–5; DECISIONS D94 |
| 1.8.0 | явный флаг с пустым значением (`--allow-project=`, `--profile=`, `--toolsets=`, `--project-id=`, `--region=`, `--zone=`) — `USAGE`, код 1, до старта (было: «флага нет», у `--allow-project=` — все проекты ключа); `evo mcp` по stdio до `initialize` отвечает `-32002` (было: обслуживал) | граница прав снималась молча (fail-open); спецификация MCP; условия 1–5; DECISIONS D89 |
| 1.8.0 | `deploy_apply` плана без хеша ключей пользователя (план до 1.8) или с изменившимися ключами при ключах в `.evo/user_authorized_keys` — `CONFIRMATION_REQUIRED`, код 3 (было: применялся, ключи дописывались как есть) | дыра в согласии (R-68); условия 1–5; DECISIONS D90 |
| 1.8.0 | каждый вызов с согласием сначала пишет намерение в `.evo/intents/`; каталог не пишется — `CONFIG_INVALID`, код 2, ничего не отправлено (было: вызов шёл в облако) | обрыв оставлял платный ресурс без следа (ось 3); условия 1–5; DECISIONS D92 |
| 1.8.0 | `destroy` записи, сделанной ключом другого сервисного аккаунта, при 404 Cloud.ru — `CONFIG_INVALID`, код 2, до вопроса, ничего не удалено (было: код 0, «уже удалена», запись и FIP стирались при живой ВМ) | ложный успех удаления (ось 3); условия 1–5; DECISIONS D93 |
| 1.8.0 | `evo stack destroy --yes --json` и MCP `stack_destroy` стека, чьи асинхронные ресурсы облако ещё удаляет, — `status: deleting`, код 0, эти ресурсы только в `deleting`, с `next_tool: stack_destroy` (было: `status: destroyed`, те же ресурсы и в `deleted`, и в `deleting`); повтор отвечает `destroyed`, когда облако закончило; `evo stack status --json` и MCP `stack_status` того же стека — `status: deleting` со списком `deleting` и `next_tool: stack_destroy`, запись 1.8.0-rc.1 `destroyed` с непустым `deleting` — тоже `deleting` (было: `destroyed`) | «удалено» при ресурсах, которые ещё тарифицируются и держат имя, — ложный успех удаления (ось 3; внешний отзыв 11.11); условия 1–5; DECISIONS D96 |
| 1.8.1 | повторный `evo deploy` (MCP `deploy`) после `deploy`, оборванного до `docker compose up` (ожидание SSH, предел вызова MCP, Ctrl-C), — после `deploy_apply` или после смены compose-файла у работающего развёртывания: загрузка и `compose up`, `--json` `status: deployed`, код 0 (было: «Compose-файл не изменился», `status: unchanged`, код 0, на ВМ ничего не выполнялось); превью не говорит «без изменений»; запись, оборванная до обновления (`deploy_apply` 1.7.1–1.7.2, смена compose на ≤1.8.0), — прежний ответ, обход `--force`; завершённое на 1.8.0 или её кандидате развёртывание `deploy_apply` — один повтор с согласием и `compose up` (без `--yes` и терминала — код 3), дальше «без изменений» (FB181-1) | ложный успех развёртывания (ось 2; cloud-e2e 186–194, разбор Fable 11.11); условия 1–5; DECISIONS D98 |
| 1.9.1 | Неполная страница Redis или Kafka (тело, поле `clusters` или элемент со значением `null`, неверный токен продолжения или обрыв ответа) возвращает `API_ERROR`, код CLI 5. Раньше такой ответ мог выглядеть как успешный список. | Ложный успех скрывал пропуск кластера при проверке имени. Решение владельца D117, условия 1–5. |
| 1.9.1 | Для явно заданного образа `evo deploy plan` и MCP `deploy_plan` передают причину ошибки чтения каталога проекта. В CLI вместо 4 возвращаются 1 при тайм-ауте, 2 при 401/403, 5 при 429/5xx или неполной выдаче, 130 при отмене внутреннего чтения. Полный поиск без совпадения и скрывающий 404 сервиса на первой странице дают одинаковый публичный ответ `NOT_FOUND` с кодом 4. При сервисном 404 на обещанном продолжении каталог не дочитан, образ не выбирается и план не сохраняется (`API_ERROR`, код 5). Ошибка маршрута шлюза при 404 на любой странице даёт `API_ERROR` с кодом 5 и подсказкой проверить адрес API. | Прежний ответ мог привести к ошибочной замене выбранного образа. Владелец одобрил переход по условиям 1–5. [D128 и решения П-78, П-80](internal/standalone/DECISIONS.md), [«Миграция»](../CHANGELOG.md#миграция). |
| 1.9.1 | `evo pg list` возвращает прежнюю ошибку чтения `API_ERROR` (код 5) также при повреждённой или неполной странице PostgreSQL. `evo pg create` останавливается до создания. Раньше неверный тип `clusters` мог разрешить превью по пустому списку. | Защита от повторного создания кластера с занятым именем. [Поручение владельца](https://github.com/shatim-ops/evo-cli/issues/2735#issuecomment-7186513669), [«Миграция»](../CHANGELOG.md#миграция). |
| 1.9.1 | После удаления ВМ `evo destroy --json` при неполной уборке меняет `status: destroyed` на `status: partial` и возвращает `cleanup_pending: true`. Код выхода 0. Для плавающего IP уборку подтверждает GET по его ID с ответом 404. | Ложный успех скрывал платный адрес или открытые правила портов. Условия 1–5, решение владельца [D127](internal/standalone/DECISIONS.md). |
| 1.9.1 | Явный `evo ca delete <имя> --wait` ждёт до 2 минут (в 1.9.0 — до 45 с). Без флага и в MCP при `ca_delete(wait=true)` предел — 45 с. При `deleting` чтение продолжается через `ca_get` с тем же именем. | Решение владельца по H14 и D74 ограничивает время, на которое зависшее удаление занимает вызов MCP. [Миграция](../CHANGELOG.md#миграция). |
| 1.10.0 | После обрыва при создании DNS-записи, маршрута VPC или публичного SNAT (`evo dns record-create`/`dns_record_create`, `evo vpc route-create`/`vpc_route_create`, `evo snat create`/`snat_create`) прежнее согласие больше не разрешает повторную отправку: скрипт с `--yes` останавливается с кодом 3, в терминале нужен ответ на отдельный вопрос, а в MCP — одноразовый `retry_confirmation` после нового явного согласия человека (пустой список сразу после обрыва не доказывает отсутствия ресурса). | Защита от повторного создания ресурса после потерянного ответа (условия 1–5). Решение владельца [D107](internal/standalone/DECISIONS.md), `changelog.d/network-create-safe-retry.md`. |
| 1.10.0 | Расширение D128 на `evo vm create`/`provision`, `evo deploy`/`deploy`, `evo deploy plan`/`deploy_plan` (включая `image:`/`image_id:` из `.evo.yaml`), `evo init --image` и `evo image get`/`image_get`: ошибки чтения каталога образов проекта и неполная выдача останавливают выбор образа, превью, создание ВМ и запись `.evo.yaml` с исходной причиной и кодом выхода (`API_UNREACHABLE`/1, `AUTH_EXPIRED`/2, `AUTH_FAILED`/2 при 403, `API_RATE_LIMITED`/5, `API_ERROR`/5, `INTERRUPTED`/130), без тихой подмены общим образом; полный пустой список и скрывающий сервисный 404 первой страницы дают `NOT_FOUND` (код 4). Карточка `evo image get`/`image_get` при непроверенной видимости общего образа возвращает код 0 без `create` и `available_in_project`, с полями `project_visibility_checked: false`, `project_visibility_reason` и `warning`. | Прежний ответ скрывал сбой чтения и мог привести к подмене образа или созданию ВМ без проверки видимости (условия 1–5). [D128 (расширение 1.10)](internal/standalone/DECISIONS.md), `changelog.d/image-catalog-visibility-parity.md`. |
| 1.10.0 | **SSH-ключи DSA (`ssh-dss`) больше не поддерживаются (D134).** Замените их на Ed25519, RSA или ECDSA и пересоздайте планы с прежним ключом. Явный DSA-ключ при создании ВМ и в сохранённом плане приводит к `CONFIG_INVALID` (код 2). ВМ в стеке проходит ту же проверку. Если в `.evo/user_authorized_keys` есть активная строка с `ssh-dss`, `stack_plan` не сохраняет задание, а `stack_apply` отклоняет уже сохранённое задание до подтверждения. Обе команды возвращают `CONFIG_INVALID` (код 2) до обращения к облаку. Локальная пара `.evo/id_ed25519*` с ключом DSA отклоняется до резервирования IP и создания ВМ. Если SSH-сервер предлагает только ключ хоста DSA, evo возвращает `SSH_HOST_KEY_UNSUPPORTED` (код 1). Перед обновлением сохранённого отпечатка проверьте новый ключ по независимому каналу. | В `golang.org/x/crypto` удалена поддержка DSA. [D134](internal/standalone/DECISIONS.md), `changelog.d/deps-xcrypto-0590.md`. |
| 1.10.0 | Доступ к созданной ВМ (`evo vm create`/`provision`, `evo deploy apply`/`deploy_apply` и стек): в защищённом режиме (ключи из окружения, `evo tools call`, MCP, старый профиль) вместо открытого `password` (и `passwords` у стека) используется SSH или относительный `access_file`/`access_files` (`0600`); для личного CLI прежнюю разовую выдачу сохраняет браузерный `evo login --for me` с тем же ключом, по HTTP нужен публичный SSH-ключ владельца; на Windows файловый вариант отказывает с `CONFIG_INVALID` до создания ресурсов. | Сгенерированный пароль больше не раскрывается в открытом виде в ответе и деталях ошибки (условия 1–5). Решение владельца [D130](internal/standalone/DECISIONS.md), `#2637`, `changelog.d/vm-access.md`. |
| 1.10.0 | Ответ Container Apps HTTP 499 `Instance type by resources not found` в `evo ca deploy`/`ca_deploy` возвращает `USAGE` и код выхода 1 (вместо `NOT_FOUND`, код 4) с подсказкой допустимых пар `cpu`/`memory` (по умолчанию `0.1`/`256Mi`). Остальной разбор HTTP 499 (`NOT_FOUND`/4 при `not found`/`не найден`, иначе `API_ERROR`/5) сохранён. | Прежний `NOT_FOUND` (код 4) не отличал отсутствующее приложение от неподдерживаемой пары ресурсов (условия 1–5). Решение владельца [D131](internal/standalone/DECISIONS.md), `changelog.d/cloud-errors-i18n.md`. |
| 1.10.0 | Строгая проверка форматов строковых аргументов `id`/`*_id` по схеме (`format: "uuid"`, локальные `plan-id` вида `plan-<12 hex>` и `stack-job-id` вида `stk-<10 hex>`, включая `project_id` в том числе под `evo mcp --allow-project` и в `stack_plan`) и проверка взаимоисключающих аргументов до обращения к API и показа превью: пустые, пробельные и синтаксически некорректные значения отклоняются с `reason: USAGE` и кодом выхода 1 (`isError: true`, `reason: USAGE` в MCP) вместо `NOT_FOUND` (код выхода 4), `CONFIG_INVALID` (код выхода 2 у `stack_plan` с неверным `project_id` под `--allow-project`) или `API_ERROR` (код выхода 5 у `evo vm list --project-id bad`). Аргументы, принимающие имя ресурса (включая `image` у `image_get`), сохраняют прежнее поведение. | Некорректный или пустой идентификатор останавливается локально без лишнего запроса в облако и без двусмысленного `NOT_FOUND` (условия 1–5). Решение владельца [D132](internal/standalone/DECISIONS.md), `changelog.d/id-formats-and-tab-completion.md`. |
| 1.10.0 | Ответ Container Apps HTTP 200 с непустым объектом ошибки операции (`op.Error`) в `evo ca deploy` и MCP `ca_deploy` возвращает `API_ERROR` и код выхода 5 (`isError: true`, `reason: API_ERROR` в MCP) вместо прежнего ложного успеха (`status: deploying`, код 0). | Прежний ложный успех скрывал отказ операции развёртывания Container Apps (условия 1–5). Решение владельца [D136](internal/standalone/DECISIONS.md), PR #2909, `changelog.d/next-step-async-tools.md`. |
| 1.10.0 | Ответ S3 с HTTP 404 без подтверждённого XML (`NoSuchBucket`, `NoSuchKey`) в командах чтения S3 (`evo s3 ls`, `evo s3 get`, MCP `s3_ls`, `s3_get`) возвращает `API_ERROR` и код выхода 5 (`isError: true`, `reason: API_ERROR` в MCP) вместо `NOT_FOUND` (код 4). Подтверждённые XML `NoSuchBucket` и `NoSuchKey` сохраняют `NOT_FOUND` (код 4) на первой странице `s3 ls`/`s3_ls` и при чтении объекта `s3 get`/`s3_get`. | Прежний `NOT_FOUND` (код 4) ошибочно классифицировал не-XML ответ шлюза или прокси как подтверждённое отсутствие бакета или объекта (условия 1–5). Решение владельца [D137](internal/standalone/DECISIONS.md), `changelog.d/mask-reflected-api-secrets.md`. |
| 1.10.0 | В `evo s3 ls` и MCP `s3_ls` HTTP 404 на странице продолжения списка (после первой страницы), в том числе с подтверждённым S3 XML `NoSuchBucket`/`NoSuchKey`, возвращает `API_ERROR` и код выхода 5 (`isError: true`, `reason: API_ERROR` в MCP) вместо `NOT_FOUND` (код 4); некорректные ответы списков (`HTTP 206` и `Content-Range`, пустые имена бакетов и ключи объектов в S3, `null` в полях `offset` или `total` в Compute) возвращают `API_ERROR` (код 5) вместо успеха (код 0). Отрицательные значения `offset` и `total` в Compute отклонялись и раньше. | Оборванный список не должен маскироваться под подтверждённое отсутствие бакета или успешный частичный результат (условия 1–5). Уточнение решения владельца [D137](internal/standalone/DECISIONS.md) (PR #2914), `changelog.d/list-reads-and-port-rule-ids.md`. |
| 1.10.0 | Пустые и пробельные значения параметров выбора (`kms_key_id`, `flavor`, `specification_id`, `attach_to` в `disk_create`, включая вложенные `manifest.vm.flavor`, `manifest.k8s.flavor`, `manifest.postgres.specification_id`, `manifest.kafka.specification_id`, `manifest.redis.specification_id` в `stack_plan`) в CLI и MCP возвращают `USAGE` (код выхода 1 в CLI; `isError: true`, `reason: USAGE` в MCP) до превью, сохранения плана и обращений в облако (было: воспринимались как незаданный аргумент с подстановкой умолчания, созданием непривязанного диска, поиском ВМ, превью или успехом). | Пустая переменная в параметре выбора не должна молча подставлять умолчание или доходить до платного создания (условия 1–5). Уточнение [D100](internal/standalone/DECISIONS.md), решение владельца от 14.12.2026 (PR #2926), `changelog.d/dogfood-validation-doctor-consent.md`. |
| 1.10.0 | Если каталог намерений `.evo/intents/` недоступен для записи, вызовы без `--yes` / `confirmed=true` и повторный запрос согласия после прерванной операции возвращают `CONFIG_INVALID` (код выхода 2 в CLI; `isError: true`, `reason: CONFIG_INVALID` в MCP) до вопроса о согласии и без отправки изменяющего запроса в облако (предварительные чтения, необходимые для проверки операции, могут выполняться; было: вопрос о согласии, код выхода 3 в CLI / `confirmation_required` в MCP); ответ об уже выполняющейся операции и превью команд CLI с `--dry-run` (код 0) сохраняются. | Согласие не должно запрашиваться на вызов, который не может записать намерение и выполниться (условия 1–5). Уточнение [D92](internal/standalone/DECISIONS.md) и [D100](internal/standalone/DECISIONS.md), решение владельца от 14.12.2026 (PR #2926), `changelog.d/dogfood-validation-doctor-consent.md`. |
| 1.10.0 | В `evo backup create` и MCP `backup_create` строгая сверка одноимённых резервных копий отклоняет с `API_ERROR` (код выхода 5 в CLI; `isError: true`, `reason: API_ERROR` в MCP) без создания новой копии: точную готовую копию с пустым, пробельным или невалидным (не-UUID) ID, несколько точных готовых копий одного источника и одноимённую копию с неопределённым или неполным источником (отсутствующие, пустые, `null` или неизвестные значения `resource_type`, отсутствующие/пустые/`null` `resource_id` или `resource`) (было: `already_exists` с кодом 0 или переход к превью и созданию). | Непригодный ID, дубли и неполные или неизвестные сведения об источнике не должны маскироваться под готовый повтор или приводить к дублированию платных копий (условия 1–5). Уточнение [D106](internal/standalone/DECISIONS.md), решение владельца от 14.12.2026 (PR #2926), `changelog.d/dogfood-validation-doctor-consent.md`. |
| 1.10.0 | В `evo deploy`, `evo deploy apply`, `evo vm create`, MCP `deploy`, MCP `deploy_apply` и MCP `provision` при отказе привязки (включая `PUT` 404/500 без подтверждения привязки контрольным чтением), невалидном IP (`netip.ParseAddr`), противоречии `floating_ip_id`/`floating_ip.id`, расхождении `VMIP` (включая продолжение `deploy_apply` с прежним `FIPID`) или неподтверждённой привязке floating IP к целевой ВМ на всех ветках (загрузочный адрес, позднее резервирование, восстановление записанного/legacy адреса, проверка интерфейса ВМ и `PUT` с контрольным чтением, кроме явной отмены и бюджета D69) развёртывание останавливается до TCP 22 и SSH с `API_ERROR` (код 5; `isError: true`, `reason: API_ERROR` в MCP) и `status: partial` (`FloatingIPID` при пустом `VMIP` и `floating_ip_unconfirmed: true` в state без ложного `unchanged` на повторе; для Cloud.ru в `deploy` и `provision` допускается устойчивое подтверждение `down` — 3 последовательных идентичных чтения владельца/интерфейса/ID/валидного IP или 2 при ограниченном бюджете, включая вложенный `down` — тогда как `deploy_apply` строго требует `in_use`/`active`, сохраняет план и персистентную привязку продолжения: исчезновение ВМ даёт `VM_NOT_FOUND` код 4, переключение подтверждённого плана на другой `vm_id` — `USAGE` код 1, исчезновение `floating_ip_id` после `creates: []` — `confirmation_required` код 3, `creating`/`attaching` сохраняет план без `API_ERROR`, а отказ или потеря ответа первичного резервирования оставляют `status: "running"` с пояснением; отсутствие внешнего IP без ошибки API в `deploy` остаётся `VM_PROVISION_FAILED`, код 1). Также: самостоятельный `evo vpc fip-attach` / MCP `fip_attach` возвращает `API_ERROR` (код 5) при неподтверждённом состоянии/владельце карточки после PUT 200/204 вместо преждевременного `attached`; `evo deploy apply` / MCP `deploy_apply` при изменении параметров сохранённого плана после превью (или утрате/повреждении файла привязки превью) возвращает `CONFIRMATION_REQUIRED` (`plan_changed_since_preview`, код 3) и требует нового согласия; `evo logs`, MCP `logs` и CLI-команда `evo verify` при неоднозначном основном интерфейсе ВМ, а также `evo verify` при расхождении или невозможности подтвердить привязанный floating IP/ВМ (ошибка токена, 5xx/404, таймаут) останавливаются до SSH/TCP-проб с `API_ERROR` (код 5); повреждённый или нечитаемый `plan-*.json` в `.evo/plans/` останавливает `evo deploy` и MCP `deploy` до создания ресурсов с `STATE_CORRUPTED` (код 1). | Продолжение развёртывания, преждевременное `attached`, открытие SSH, TCP-пробы по неподтверждённому IP, ложное `unchanged`, подмена цели или параметров плана после превью либо пропуск повреждённого плана при сбое/противоречии привязки давали ложный успех, дублирование платных ресурсов или несогласованное состояние (условия 1–5). Уточнение [D107](internal/standalone/DECISIONS.md), `changelog.d/cli-error-language-and-vm-left-hints.md`. |
| 1.10.0 | После потери ответа на создание диска и при пустом списке повтор `evo disk create --yes` останавливается с `CONFIRMATION_REQUIRED` (код 3). MCP `disk_create` с `confirmed=true` возвращает `status: confirmation_required` и одноразовый `interrupted.retry_confirmation`. Проверьте `evo disk list` / `disk_list` и получите новое согласие человека в терминале или передайте `retry_confirmation` в MCP после его согласия. | Защита от второго платного диска после обрыва связи (условия 1–5). Расширение [D107](internal/standalone/DECISIONS.md) от 18.12.2026, `changelog.d/intent-receipts-lifecycle.md`. |
| 1.10.0 | Расширение защиты повтора создания на `evo vm create` и MCP `provision`: при повторе после потерянного ответа и пустом списке `evo vm create --yes` завершается с `reason: CONFIRMATION_REQUIRED` и кодом выхода 3 вместо повторного POST, а MCP `provision` с `confirmed=true` возвращает `status: confirmation_required` с полем `interrupted.retry_confirmation` (в схему `provision` добавлен одноразовый аргумент `retry_confirmation`); нечитаемая или повреждённая квитанция создания останавливает вызов до отправки с `reason: CONFIG_INVALID` и кодом выхода 2. | Исключить создание второй платной ВМ после обрыва связи или при повреждённой локальной квитанции (условия 1–5). Решение владельца от 14.12.2026 — расширение [D107](internal/standalone/DECISIONS.md) (PR #2924), `changelog.d/intent-receipts-lifecycle.md`. |
| 1.10.0 | Повтор принятого создания после истечения `madeMaxAge` (2 ч) больше не удаляет квитанцию автоматически по возрасту: при продолжающейся операции (`done=false`) возвращается `status: waiting` с `repeat_of` (код 0) без второго POST; при неизвестном исходе (ошибка чтения, недоступный список при завершённой/`NOT_FOUND` операции или нечитающий следующий шаг) квитанция сохраняется и повтор (включая `--yes` и `confirmed=true`) возвращает `status: confirmation_required` (`reason: CONFIRMATION_REQUIRED`, код выхода 3 в CLI, `isError: true` в MCP) без второго POST; обычный переход к новому созданию разрешается только после подтверждённого отказа операции или подтверждённого отсутствия ресурса. | Истечение локального окна не доказывает, что ранее принятое создание не завершилось в облаке, и не должно открывать безусловный дубль ресурса (условия 1–5). Решение владельца от 14.12.2026 — расширение [D113](internal/standalone/DECISIONS.md) (PR #2924), `changelog.d/intent-receipts-lifecycle.md`. |
| 1.10.0 | Имя создаваемого floating IP выводится в превью: в структурированном `CreatePreview` (`provision`, `deploy_apply`, создание новой ВМ в `deploy`) — элементом `{"key": "floating_ip_name", "value": "<имя>"}` в `preview.params` (в CLI `--json` — внутри `preview.details.preview.params` или `error.details.preview.params`), а при обновлении существующего развёртывания без внешнего IP в `deploy` — отдельным полем `floating_ip_name` (в CLI `--json` — `preview.details.floating_ip_name`). Предупреждение о смене выбора или истечении превью возвращается в поле `warning` в MCP и в `error.message` в CLI `--json` (отдельного поля `error.details.warning` в CLI нет). При изменении выбранного floating IP или истечении превью (TTL 15 мин; для `deploy_apply` ограничен также сроком плана): в **MCP (`provision`, `deploy`, `deploy_apply`)** подтверждённый вызов останавливается до `POST` с `status: "confirmation_required"` (`isError: true`), `warning`, обновлённым превью и новым `preview_token` (включая повторную смену выбора и частичное создание ВМ в `deploy_apply` с `vm_id` и `plan_id`); в **CLI `evo deploy apply`** различаются три состояния — (1) при смене выбора внутри действующего превью обновлённый выбор сохраняется на диске и возвращается код выхода 3 (`CONFIRMATION_REQUIRED`) с предупреждением в `error.message`, новым `preview_token` (`error.details.preview_token`) и подсказкой со скрытым флагом `--confirm-preview <токен> --yes` (в том числе при повторной смене выбора и после частичного создания ВМ — повтор с новым токеном подхватывает ВМ без дублирования), (2) при истечении TTL превью (15 мин) при действующем плане прежний токен недействителен и требуется заново проверить выбор и получить актуальное подтверждение (возможен дополнительный цикл с кодом 3, `floating_ip_name_checked=false` и без подсказки `--confirm-preview` до повторного сохранения проверенного превью; платных записей без согласия нет), (3) при истечении срока самого плана требуется построить новый план; в **CLI `evo deploy` и `evo vm create`** при смене выбранного floating IP между превью и `POST` (включая `--yes`, а в `evo deploy` также устаревший `--confirm-preview` после смены списка floating IP) выполнение останавливается до `POST` с кодом выхода 3 (`CONFIRMATION_REQUIRED`), предупреждением в `error.message`, обновлённым превью с новым именем и новым `preview_token` (`evo vm create` флаг `--confirm-preview` не принимает). При вызове MCP `provision` (и `evo tools call provision`) без явного `name` ВМ получает предсказуемое свободное имя `evo-vm`, `evo-vm-2`, … вместо имени с временной меткой (в CLI команда `evo vm create <name>` требует позиционный аргумент `<name>`). В личном CLI на Windows для публичной ВМ только с паролем (без SSH-ключа) без гарантированного локального сохранения доступа операция отклоняется с `CONFIG_INVALID` до создания ресурсов (вариант — передать SSH-ключ). | Подтверждение должно соответствовать фактическому имени floating IP и ВМ; тихая подмена адреса после согласия недопустима (условия 1–5). [D135](internal/standalone/DECISIONS.md), `changelog.d/preview-body-unnamed-tail.md`. |
| 1.11.0 | В `evo mcp` и `evo agent setup` пустой элемент `--toolsets` или неизвестная группа после `all` вызывает `USAGE` (код 1). Уберите пустые элементы и используйте `all` отдельно. | D89, однозначный выбор групп. |
| 1.11.0 | При сбое чтения групп безопасности `evo deploy --dry-run` возвращает превью и код 0 вместо 2 или 5. Проверьте `preview.details.port_rules.status` и `reason` при `not_checked`. | D31, непроверенные правила в превью. |
| 1.11.0 | В скриптах для `pg_db_delete` и `pg_user_delete` запрашивайте подтверждение только при `confirmation_required`. Если получен `USAGE` для создаваемого кластера, дождитесь готовности. При `already_deleting=true` проверьте результат позже. | D61 и D44, проверка состояния родительского кластера до запроса согласия. |
| 1.11.0 | При `rebuilding` у ВМ и `reimaging`, `backing_up`, `image_creating` у диска evo раньше мог запросить согласие на удаление. Теперь удаление отклоняется до согласия даже с `--yes`. Дождитесь завершения операции и повторите команду. | [D143](internal/standalone/DECISIONS.md), расширение D53 и D61 для защиты занятого ресурса. |
| 1.11.0 | Браузер, kubectl и Helm теперь получают только разрешённые переменные окружения. Для прокси используйте адрес без `@`. Иначе переменная исключается с предупреждением в stderr. Проверьте `HELM_CONFIG_HOME` и `HELM_DATA_HOME` перед запуском Helm. | [D144](internal/standalone/DECISIONS.md), защита учётных данных от передачи дочерним процессам. |
| 1.11.0 | `disk_delete`, `disk_attach` и `disk_detach` до согласия возвращают `USAGE` (код 1) при подключении к Bare Metal или `API_ERROR` (код 5) при неизвестных подключениях. Проверьте `servers`, `vms` и `not_checked` в `disk_get`. Отсоедините диск от Bare Metal отдельно. При нечитаемом `vms` операция `backup_create` для ВМ останавливается до расчёта цены. | [D145](internal/standalone/DECISIONS.md), раздельный учёт ВМ и Bare Metal для защиты данных. |
| 1.11.0 | В `evo pg user-create`, `evo tools call pg_user_create` и MCP `pg_user_create` пароль с некорректным UTF-8 или NUL отклоняется до согласия и сети. Некорректный UTF-8 в `--args-file` и `--args-json` и непарные суррогаты UTF-16 в JSON-аргументах этих флагов и MCP `tools/call` также дают `USAGE` (код выхода 1 в CLI, `isError: true` в MCP). Раньше вызов мог дойти до `CONFIRMATION_REQUIRED` (код 3) и отправить после подтверждения пароль с подменой символов на `U+FFFD`. Клиент отбрасывает тело любой ошибки `CreateUser`. При HTTP 400 возвращается `API_ERROR` (код выхода 5) с нейтральной подсказкой вместо возможного `NOT_FOUND` (код 4) по тексту `not found`. | Защита от подмены пароля, его раскрытия в ошибке и неверного вывода об отсутствии ресурса (условия 1–5). Решение владельца [D139](internal/standalone/DECISIONS.md) от 23.12.2026 (PR #3005), `changelog.d/pg-user-create-400-hint.md`. |
| 1.11.0 | Имена внешних групп `cnapp`, `wf` и `repo` зарезервированы встроенным шлюзом. При конфликте издатель переименовывает модуль и заново подписывает каталог. Для `--module-token-source file` или `env` укажите внешние группы в `--toolsets`. Без явного выбора и с `all` сервер возвращает `USAGE` (код 1). | [Названия групп и выбор токена для внешних модулей](internal/standalone/DECISIONS.md). Защита от неявной смены учётной записи при обновлении. |
| 1.11.0 | Раньше `evo k8s kubeconfig` и MCP `k8s_kubeconfig` по умолчанию выдавали конфигурацию с OIDC-токеном сервисного аккаунта без согласия (код выхода 0 в CLI). Теперь при `embed_token=true` без согласия evo показывает превью до получения токена (код выхода 3 в неинтерактивном CLI, `isError: true`, `reason: CONFIRMATION_REQUIRED` в MCP). После одобрения передайте `--yes` или `confirmed=true`. С `--embed-token=false` или `embed_token=false` конфигурация по-прежнему доступна без согласия (код 0). Для изменения конфигурации через `k8s_kubectl config` и команд с `--raw` или `--flatten` также нужно согласие. Ограничения H6 сохранены. | Защита от раскрытия токена без согласия (условия 1–5). Решение владельца [D140](internal/standalone/DECISIONS.md) от 26.12.2026, [`changelog.d/create-preview-and-kubeconfig.md`](../changelog.d/create-preview-and-kubeconfig.md). |
| 1.11.0 | Раньше в MCP `lb_create` с `confirmed=true` мог создать балансировщик в другой зоне, подсети или VPC после изменения целевой группы. Теперь для [созданий с вычисляемыми параметрами](mcp.md#подтверждения) передайте `confirmed=true` и одноразовый `preview_id` из одобренного превью в той же сессии. Если идентификатор отсутствует, истёк, уже использован или изменились проект, аргументы, размещение либо цена, evo возвращает новое превью без создания ресурса (`isError: true`, `reason: CONFIRMATION_REQUIRED` в MCP, код выхода 3 в CLI). Для `provision` по HTTP без сессии передайте `preview_token`. CLI передаёт идентификатор автоматически, в том числе с `--yes`. | Защита от платного создания на условиях, которых пользователь не одобрял (условия 1–5). Решение владельца [D141](internal/standalone/DECISIONS.md) от 26.12.2026, [`changelog.d/create-preview-and-kubeconfig.md`](../changelog.d/create-preview-and-kubeconfig.md). |
| 1.11.0 | Раньше `evo pg db-delete`, `evo pg user-delete` и `evo secret delete` (MCP `pg_db_delete`, `pg_user_delete`, `secret_delete`) могли запросить согласие (`CONFIRMATION_REQUIRED`, код 3) до проверки состояния. Теперь при `DEPLOYING` кластера PostgreSQL команды возвращают `USAGE` (код выхода 1 в CLI, `isError: true`, `reason: USAGE` в MCP). При `ERASING` кластера или `DELETING` секрета ответ — `deleting`, при `ERASED` или `DESTROYED` соответственно — `already_deleted` (оба с кодом 0, для уничтоженного секрета `existed=false`). Повторный `DELETE` не отправляется. С `--allow-project` MCP перед удалением заново сверяет проект и для чужого или уже удалённого ресурса возвращает `isError: true`, `reason: NOT_FOUND` (соответствует коду 4 в CLI). Подтверждайте только при `confirmation_required`. | Защита от повторного удаления и удаления за пределами разрешённого проекта (условия 1–5). Решение владельца [D142](internal/standalone/DECISIONS.md) от 26.12.2026, [`changelog.d/rel15-delete-state-checks.md`](../changelog.d/rel15-delete-state-checks.md). |
| 1.11.0 | Если указанная конфигурация Managed Kubernetes есть только для другого назначения, `evo k8s plan` (`k8s_plan`) возвращает `USAGE` (код 1) вместо плана с кодом 0. Для `evo k8s create` (`k8s_create`) и `evo k8s add-nodepool` (`k8s_add_nodepool`) отказ происходит до согласия (код 1 вместо 3 без подтверждения). Выберите имя по `purpose` в `evo k8s options` или уберите `--flavor`. | Решение владельца [D29](internal/standalone/DECISIONS.md) от 27.12.2026 (условия 1–5). Одинаковые имена могли дать план с идентификатором другой роли. [Миграция](../changelog.d/k8s-flavor-purpose.md). |
| 1.11.0 | При HTTP 403 на первой странице `evo org quotas` и `evo tools call org_quotas` возвращают код 5 вместо 0, а MCP `org_quotas` — `isError: true` вместо `false`. Вместо проверки `status == "unavailable"` обрабатывайте ошибку `API_ERROR` с `http_status: 403`. | Скрипт или агент мог принять отказ в доступе за пустой список квот. Решение владельца [D147](internal/standalone/DECISIONS.md#чтение-квот-организации-29122026) от 29.12.2026 (условия 1–5). |
| 1.12.0 | Для секретов из файлов и stdin установлен предел 64 КиБ на значение, для манифестов и `tools call --args-file` встроенных инструментов — 4 МиБ. При превышении лимита, вводе из FIFO по имени, праве записи для всех (`o+w` или широкий ACL Windows) либо двух читателях stdin команда возвращает `USAGE` (код 1) без пути и значения. Замените `<(cmd)` конвейером с одним `-` и ограничьте права записи. | Защита от раскрытия секретов, подмены ввода и зависания при чтении. Решение владельца [D148](internal/standalone/DECISIONS.md#локальные-файлы-и-stdin-01012027) от 01.01.2027 (условия 1–5). [Миграция](../changelog.d/local-file-input.md). |
| 1.12.0 | `evo disk resize` (`disk_resize`) отправляет один запрос на увеличение диска. Раньше повтор мог завершиться с кодом 0. Теперь при HTTP 401 обновите учётные данные (`AUTH_EXPIRED`, код 2), при HTTP 429 дождитесь снятия ограничения (`API_RATE_LIMITED`, код 5). При HTTP 3xx или HTML-странице прокси, даже пустой при HTTP 4xx, исход неизвестен (`API_ERROR`, код 5). Перед повтором проверьте размер через `evo disk get`. | Повтор записи без нового согласия. Решение владельца [D149](internal/standalone/DECISIONS.md#однократная-отправка-запросов-02012027) от 02.01.2027 (условия 1–5). [Миграция](../changelog.d/single-send.md). |
| 1.12.0 | `disk_resize` мог вернуть код 0 при неполном ответе. Теперь при неожиданном статусе 2xx, ответе без JSON, ошибке в объекте диска или чужом `id` команда возвращает `API_ERROR` (код 5). Проверьте размер через `evo disk get` перед повтором. | Ответ не подтверждает увеличение нужного диска. [D149](internal/standalone/DECISIONS.md#однократная-отправка-запросов-02012027). |
| 1.12.0 | При пустом, пробельном или отсутствующем `id` операции `vpc_route_delete`, `vpc_delete`, `lb_delete` и `tg_delete` возвращают `API_ERROR` (код 5) вместо `deleting` с кодом 0. Перед повтором проверьте состояние ресурса в Cloud.ru. Для маршрута вызовите `evo vpc routes`. | Без идентификатора операции нельзя подтвердить начало удаления. [D149](internal/standalone/DECISIONS.md#однократная-отправка-запросов-02012027). |
| 1.12.0 | Раньше `evo disk resize` и MCP `disk_resize` могли запросить согласие без достоверного размера диска. Теперь при отсутствующем или некорректном `size` команда возвращает `API_ERROR` (код 5) до согласия. Проверьте размер через `evo disk get`. | Нельзя проверить, что диск увеличится. [D150](internal/standalone/DECISIONS.md#однократная-отправка-запросов-02012027). |
| 1.12.0 | Раньше `evo disk resize` и MCP `disk_resize` могли отправить PUT после изменения диска. Теперь при изменении аргументов или истечении срока действия превью в той же сессии команда показывает новое превью. При изменении карточки между превью и PUT, в том числе за время ожидания локальной блокировки, команда также останавливается без записи. В этих случаях она возвращает `CONFIRMATION_REQUIRED` (код 3). Если диск уже достиг запрошенного размера или больше, команда возвращает `USAGE` (код 1). Проверьте диск через `evo disk get` и при необходимости подтвердите увеличение заново. | Изменились условия согласия. [D150](internal/standalone/DECISIONS.md#однократная-отправка-запросов-02012027). |

### Допуск к выпуску

Перед каждым слиянием в `main` или `release*`, каждым тегом `v*` (включая
rc) и приёмкой итогового акта `cloud-e2e` обязателен независимый внешний
гейт (`CLAUDE.md` §0, правила 1–2). Независимый от автора проверяющий
сверяет точный SHA, объём, результаты и разрешения владельца. Без его
подтверждения действие запрещено. При смене SHA повторите проверку.
На конкретный тег и SHA получите отдельное «да» владельца.

**Правило 4 + 1.** В акте сохраняйте исходный статус каждой проверки
без изменений — `PASS`, `FAIL`, `SKIP` или `UNKNOWN`. Для обязательного
результата, отличного от `PASS`, требуется отдельный письменный `WAIVED`
владельца с указанием проверки, SHA и причины. Исключения на другой SHA
не переносятся. При `remaining > 0` допуск и `WAIVED` запрещены. Сверьте
уборку по каждому виду ресурсов. При `unknown` одно лишь `remaining=0`
не подтверждает чистоту.

### Порядок выпуска

0. Стабильный релиз. Сначала кандидат — коммит `main` с последним
   продуктовым PR версии (решение владельца 27.10, ретро 1.3.1):
   - запустите `gh workflow run api-contract.yml` через `workflow_dispatch` на
     кандидате. Сверьте SHA запуска и дождитесь зелёного результата с
     `error=0` по всем сервисам. Без него тег ставить нельзя.
   - два независимых аудита на одном SHA (`CLAUDE.md` §5) — по diff от
     прошлого тега для patch, полные для minor и major. Продуктовый PR
     после аудита требует дополнения обоих заключений по его diff. Для PR
     только в `docs/` и `changelog.d/` дополнение аудита не требуется.
     Его diff согласуется с владельцем при сохранении правил 1, 6 и 7
     §0 `CLAUDE.md` (ретро «релиза» 1.7, #878).
   - сверка охвата тестов с поверхностью продукта — «Процесс · N» (CLAUDE.md
     §0, правило 3): каждая новая поверхность версии (группа инструментов,
     встроенный скилл и карточки групп, журнал, режим сервера) имеет
     инвариант на свой риск или строку плана «Процессу»; итог — строкой в
     аудите;
   - `cloud-e2e` на кандидате (ru.AZ-2) — принятый по правилу 4 + 1 акт,
     `cleanup_only` — без остатков.
     Объём (решение владельца 28.10, кандидат 1.5.0): у minor и major — все
     области, `os_smoke`, `k8s_smoke`, `dbaas_smoke` и каждая область live
     (`*_smoke`); пробы (`*_probe`) — по своим строкам плана. У patch — e2e и
     области сервисов, которые трогает diff от прошлого тега. Объём, номера
     прогонов и не прошедшие области с причиной — в `handoff/<версия>.md`.
     Job прогона ждут одобрения владельца в окружении `cloud-e2e`: Actions → прогон →
     **Review deployments** → Approve. Ключи Cloud.ru (`CLOUDRU_KEY_ID`,
     `CLOUDRU_SECRET`, `CLOUDRU_PROJECT_ID`, `CLOUDRU_S3_*`) лежат только в
     секретах окружений: `cloud-e2e` — ключ с правом изменений, с одобрением;
     `cloud-readonly` — ключ наблюдателя для `api-probe`, job `readonly` и
     `cloud-readonly-os` (те же чтения на Windows и macOS), без одобрения. В секретах репозитория их быть не должно — их видит любой
     workflow без `environment:`.

   После приёмки акта `cloud-e2e` подготовьте PR версии в `main`. Он меняет только
   `CHANGELOG.md` и документы, поэтому повторный
   cloud-e2e на нём не нужен. Продуктовый PR, слитый после кандидата (до
   PR версии или после него), делает новым кандидатом свой коммит:
   дополнение аудита и cloud-e2e — заново, на нём; PR «(процесс)» кандидата
   не меняет. Состав PR версии:
   - фрагменты `changelog.d/` — в «[Не выпущено]»: `python3
     scripts/changelog.py fold` (`changelog.d/README.md`);
   - `CHANGELOG.md`: «[Не выпущено]» → «[X.Y.Z] — ГГГГ-ММ-ДД» (дата тега)
     и новый пустой «[Не выпущено]» сверху; ломающие изменения (если minor
     — только как исправления, см. выше) — в разделе «Миграция» в начале версии;
   - `README.md`, раздел «Что сейчас можно (vX.Y.Z, …)»: версия, дата и
     главное новое этой версии;
   - убрать «до выхода `v1.0.0` стабильного релиза нет» и примеры с
     `CLOUDRU_VM_VERSION=v1.0.0-rc.N` из `README.md`, `docs/install.md`,
     `docs/guide.md`: `install.sh` без версии ставит последний стабильный;
1. `main` зелёный в CI (в том числе `TestCommandsDoc` и `TestToolsDoc`: `docs/commands.md` и `docs/tools.md` совпадают с бинарём); локально `goreleaser check` и, по желанию,
   `goreleaser release --snapshot --clean --skip=sign,sbom` — в `dist/` 6 архивов (в каждом `evo` и alias `cloudru-vm` до v2.0) и `checksums.txt`; с `syft` в `PATH` и без `sbom` в `--skip` — ещё SBOM каждого архива.
2. Тег ставится на коммит слияния PR версии в `main`. Облачная сессия
   ставит его только через `tag.yml`: она пушит лишь свои ветки, прямой push
   тега — 403. Локально — `git tag -a v1.2.3 -m v1.2.3 && git push origin
   v1.2.3`. Через `tag.yml`: Actions → **tag** → Run workflow с `tag` и полным `sha` коммита в `main`
   (`gh workflow run tag.yml -f tag=v1.2.3 -f sha=…`). Он ставит тег и сам
   запускает `release.yml` на нём; identity подписи та же (`release.yml@refs/tags/…`).
   Тег может поставить и агент (через `tag.yml`), но выпуск ждёт владельца:
   первый job `release.yml` — в окружении `release` (одобряет только владелец,
   только для тегов `v*`). Actions → прогон release → **Review deployments** →
   Approve. Отклонённый прогон оставляет тег без релиза; номер не
   переиспользуется, следующий — X.Y.(Z+1).
3. `release.yml` после одобрения гоняет весь `ci.yml`, затем goreleaser: архивы, SBOM архивов
   (`*.sbom.json`, SPDX), `checksums.txt`, подписи cosign keyless (`*.sigstore.json`), GitHub
   Release; затем attestation происхождения каждого файла из `checksums.txt`. Образ MCP-сервера
   подписывается cosign по digest. `-rc.N` публикуется как pre-release.
4. **POST-RELEASE.** После публикации сверьте SHA коммита под тегом
   и его `commit^{tree}` 1:1 с одобренными для выпуска. Подтвердите удаление
   ветки PR версии после сверки squash (`POST-MERGE`, `CLAUDE.md` §0, правило 2).
   Проверьте подпись скачанного `checksums.txt` (пример для `v1.2.3`):

   ```
   cosign verify-blob --bundle checksums.txt.sigstore.json \
     --certificate-identity-regexp '^https://github.com/shatim-ops/evo-cli/\.github/workflows/release\.yml@refs/tags/v' \
     --certificate-oidc-issuer https://token.actions.githubusercontent.com checksums.txt
   sha256sum --ignore-missing -c checksums.txt
   ```

   С cosign v2 (v2.4+) добавьте `--new-bundle-format`: бандл подписи — sigstore
   v0.3, его пишет cosign v3 из `release.yml`.

   `v1.0.0-rc.1` и `rc.2` выпущены до переименования репозитория: их identity —
   `shatim-ops/cloudru-vm-cli`.

   С 1.3.0 (решение владельца В8) ещё три проверки:

   ```
   # SBOM архива — в checksums.txt, sha256sum -c выше проверил и его
   jq '.packages | length' evo_1.3.0_linux_amd64.tar.gz.sbom.json
   # происхождение: собран release.yml этого репозитория из тега
   gh attestation verify evo_1.3.0_linux_amd64.tar.gz --repo shatim-ops/evo-cli \
     --signer-workflow shatim-ops/evo-cli/.github/workflows/release.yml
   # образ MCP-сервера — только когда он публикуется (D32): подпись того же
   # workflow; полное имя образа — в строке «Образ опубликован» лога job image
   cosign verify <реестр>.cr.cloud.ru/evo:1.3.0 \
     --certificate-identity-regexp '^https://github.com/shatim-ops/evo-cli/\.github/workflows/release\.yml@refs/tags/v' \
     --certificate-oidc-issuer https://token.actions.githubusercontent.com
   ```

   ```
   # проверка редиректа latest на новый тег после публикации в cloud-ru/evo-cmcp (с 1.9.2)
   curl -sI https://github.com/cloud-ru/evo-cmcp/releases/latest | grep -i '^location:'
   # ожидается: location: https://github.com/cloud-ru/evo-cmcp/releases/tag/vX.Y.Z
   ```

   Впервые — на `1.3.0-rc.1`: все шесть архивов с SBOM в `checksums.txt`,
   `gh attestation verify` проходит (проверено 23.10). Образ пока не
   публикуется (D32: общий MCP-сервер не делаем, только локальная установка),
   поэтому `cosign verify` образа — с первого релиза, в котором образ выйдет.
   Если тогда реестр не примет подпись (тег `sha256-….sig`), job `image`
   красная, а образ уже опубликован без подписи: это находка rc, до
   стабильного тега.

5. Неудачный релиз. Опубликованные тег и Release **не удаляются**: архивы
   уже могли скачать, а подписи лежат в журнале прозрачности Rekor.
   - Release помечается **pre-release**, к заголовку — «Отозван: ставьте
     X.Y.(Z+1)», в описании — что сломано. `install.sh` без версии берёт
     `/releases/latest`, куда pre-release не попадает, — установка по
     умолчанию сразу возвращается к предыдущему стабильному.
   - Кто уже поставил: `CLOUDRU_VM_VERSION=<предыдущий тег>` в команде
     установки — откат одной командой (`docs/install.md`).
   - Docker-образ: `:latest` сдвинулся на сломанную версию; до patch —
     вернуть `:latest` на предыдущий тег в реестре вручную.
   - Исправление — следующий patch; опубликованный номер не
     переиспользуется.
   - Тег удаляется (`git push --delete origin v1.2.3`) только если
     `release.yml` не дошёл до публикации: одобрение отклонено или сбой до
     goreleaser. Номер и тогда не переиспользуется.

6. Передача дел — после тега и до слияния следующего PR в `main`: релизная сессия пишет `docs/internal/handoff/<версия>.md`
   по шаблону `docs/internal/handoff/README.md` (выпущено, открыто,
   следующая версия, сессии) и сливает его вместе с отметкой версии в
   `docs/internal/release-plan.md`. Без передачи релиз не закрыт: новая
   сессия берёт контекст только из файлов (`CLAUDE.md`, «Старт сессии»).
   Начиная с 1.12.0 история и передача версии, ретро всех ролей, сводка
   плана и таблица пропущенных дефектов входят в единый
   `docs/internal/handoff/N.md`. Отдельные `N-journal.md` и `N-relay.md`
   не создаются. Журналы 1.3.1–1.9 и их проверки сохраняются.
   До передачи каждая роль пишет ретро в этом едином файле по шаблону
   «Ретро ролей» из `docs/internal/handoff/README.md` с закрытым списком
   результатов. «Релиз» сводит ретро и пишет строку счёта. Правила из
   ретро — одним PR по согласованию с владельцем.
   Рядом с ретро «релиза» — сводка плана (`docs/internal/handoff/README.md`,
   «Сводка плана»): что сделано, что отстаёт, умолчание на каждую отстающую
   строку и issue `решение` владельцу. Её пишет каждая закрывающаяся
   релизная сессия, не только последняя в версии.
   Окно передачи — не дольше 24 часов после тега (решение владельца 29.10,
   #578): прошли сутки — очередь PR в `main` открывается, job `handoff`
   больше не держит её, а недописанное в `handoff/<версия>.md` релиз
   дописывает следующим своим PR. Продлить окно может только владелец —
   issue `решение`; тогда очередь держит релиз, а не CI.
   Сессию «релиз» следующей версии создаёт владелец вручную, а не
   закрывающаяся сессия; она первой открывает сессию фазы 0 («Старт
   версии — фаза 0»), а сессии ролей своей версии — после слияния её PR, с
   первыми сообщениями (решение владельца 31.10, #597): облако ограничивает глубину
   цепочки сессий, созданных сессиями, восемью, а цепочка «релиз N создаёт
   релиз N+1» растёт на звено каждую версию.

### Старт версии — фаза 0

До старта ролей «N — релиз» первым действием открывает отдельную
read-only сессию фазы 0 (шаг 6, решение владельца 10.11, пилот — 1.9).
Она читает `docs/internal/handoff/<N-1>.md` (с 1.12.0 это единая передача
с ретро), следует `docs/internal/briefs/phase-0.md` и готовит один PR
с планом в `docs/internal/`. «N — релиз» сливает его после согласия
владельца, заключения «Риска» и независимого внешнего гейта.

В PR входят следующие разделы.

1. **Объём.** Строки плана версии из бэклога, реестра находок прошлой
   версии и реестра рисков; каждая — с хозяином-ролью. Кандидаты на перенос
   и спорное — одним опросом владельцу до слияния.
2. **Устройство работы.** Блоки и порядок; число сессий «разработки» и
   деление между ними по файлам; что требует заключения «Риска» и
   инварианта «Процесса» до слияния. Сверьте бюджет `tools/list` для RU
   с `--allow-project` (рабочий потолок 192 512 Б). Перечислите поимённо
   защищённые файлы и цель каждой правки для согласования без масок
   (`CLAUDE.md` §0, правило 6).
3. **Календарь гейта.** Шаги владельца (живые пробы, проходы на своих
   машинах, уборка в консоли, решения) и прогоны, которым нужно «да», — с
   датами, от которых зависит rc.1.
4. **Начальные срезы ролей** (`state/<роль>.md`) и критерии гейта rc.1.

Сессии ролей «релиз» открывает только после слияния этого PR (CLAUDE.md,
§0, правило 5); брифы — ссылкой на строки плана и срезы, не сообщением.
Заключение «Риска» к PR фазы 0 (правило 7) даёт «Риск · N−1»: эта сессия не
закрывается до заключения, хотя окно передачи после тега уже идёт.
Срезы ролей от фазы 0 — стартовые: с открытия роль владеет своим срезом и
правит его первым PR; список заключений и инвариантов в плане — прогноз,
триггеры правила 7 и §6 действуют по факту.
Сессия фазы 0 закрывается после слияния. Аудит перед тегом проводят
независимые сессии без доступа к рассуждениям фазы 0.
Метрики пилота (в `handoff/N.md`, «Метрики версии»): опросов владельца по
ходу версии, находок, потерянных к аудиту, пересечений сессий, дней от
старта до rc.1, строк плана, добавленных после старта, — против 1.8; если
после старта добавлено больше трети строк объёма — «релиз» выносит владельцу
пересмотр плана. В бриф аудита перед тегом: план фазы 0 — не
доказательство охвата, аудит сверяет diff с реестрами, а не с планом.

### Release candidate

Перед каждым тегом rc запустите `gh workflow run api-contract.yml`
(`workflow_dispatch`). Обязателен зелёный прогон для SHA кандидата с
`error=0` по всем сервисам. После изменения кандидата повторите проверку.

Проверяйте выпуск evo и публикацию каталога К1 отдельно.

- **Теги rc и стабильного выпуска.** На точном SHA кандидата должны
  пройти все контроли текущего `weekly-mutation.yml` и парный прогон
  `Supply CI (s1-paired-matrix)`. При смене SHA повторите проверки.
  Если боевой каталог К1 ещё не подписан, явно укажите это в заметках
  выпуска CLI.
- **Подписание и публикация боевого каталога К1 в `evo-gateway-supply`.**
  До подписания пройдите живой `cloud-e2e-modules.yml` (П1–П5).
  Перед подписанием и публикацией сверьте `evo_cli_sha`, `supply_sha`
  и `index_sha256` с результатами этого прогона. Если хотя бы одно
  значение отличается, повторите проверку на публикуемой паре и индексе.

Minor, который меняет поверхность для агентов (наборы инструментов, режимы
сервера MCP, новые проверки согласия), выходит сначала как `-rc.1`.
Patch выходит без rc.

**Окно догфуда до стабильного тега — 24–72 ч** от последнего коммита
исполняемого кода бинаря. Каждое изменение в `cmd/**`, нетестовом
`internal/**`, `internal/gateway/packs/**`, `Dockerfile`, `install.sh`
или `.goreleaser.yaml` запускает отсчёт заново. Это касается и адаптеров
в `internal/gateway/packs/**`, встроенных в бинарь через `//go:embed`.
Сократить или пропустить окно можно только по письменному исключению
(waiver) владельца на конкретный SHA.

После `rc.N` любое исправление `CRITICAL` или `HIGH` в evo либо новое
ломающее решение `D*` требует выпуска `rc.(N+1)` до стабильного тега.
Исключение для окна догфуда не отменяет обязательный следующий rc.

Перед тегом rc — сводка остаточных рисков «Риска · N» (`CLAUDE.md` §0,
правило 7): «не готово» — тега нет без «да» владельца. Перед тегом rc
фрагменты `changelog.d/` вливаются в «[Не выпущено]» тем же
`python3 scripts/changelog.py fold` отдельным PR: `CHANGELOG.md` в архиве rc
называет всю версию, раздел версии не создаётся.

На каждом rc — агентный аудит (решение владельца 29.10, #578): агент-оператор
выполняет бытовые поручения через evo по брифу «Процесса»
(`evo-internal/briefs/`), в облачной изолированной сессии — не локальной
(сон машины, секреты в истории сессии), сначала без скилла (M0), затем со
скиллом. Оценка — по осям §6 `CLAUDE.md`. Находки разбирает независимый
аудитор, затем «Процесс» и «разработка». Итог передают владельцу.
На живой запуск нужно его «да». Находки `CRITICAL` и `HIGH` в evo
исправляют до стабильного тега с обязательным `rc.(N+1)`.

### Сборка до тега — людям и агентам

Сборку `evo-dev` или rc для проверки людьми (владелец, коллеги) и агентами
«релиз» выдаёт только после одного полного живого прохода пути, который
она проверяет, — для входа «`evo login` → `evo whoami` → `evo logout`».
Не было такого прохода — в брифе первой строкой: «до конца не проходила»,
и проверка начинается с этого пути (решение владельца 06.11, ретро
«релиз · 1.8»: выдача роли ни разу не прошла живьём до аудита Grok, #1087).

Бриф владельцу или коллегам на живой шаг — интерактивный HTML: у каждого
шага кнопка «Копировать», результат печатает скрипт; бриф прогнан на чистой
машине до выдачи (ретро «Процесса» 1.8, #1058).

### Отчёт агентного прогона

В каждой строке отчёта агентного прогона — класс данных (`REAL` — настоящий ключ или копия настоящего config, `FAKE` — выдуманные значения, `MIXED`, `NONE`) и класс выполнения (`E2E` — облачная операция с результатом, `NEG` — ожидаемый отказ облака, `AUTH-NOGRANT`, `LOCAL`, `NOT-RUN`), командная строка с маской секретов, время начала и конца, код выхода и контрольная группа, которая показывает, что метод различает исход. Итог готовности считается только по `REAL` + `E2E`; локальные проверки на фикстурах — находки для тестов «Процесса», а не свойства продукта (решение владельца 10.11, сверка фиктивных прогонов R3–R5).

**Разнос находок.** Каждый отчёт прогона, аудита или внешнего отзыва «релиз» разносит в реестр находок версии (`evo-internal/runs/FINDINGS-LEDGER-<версия>.md`): у каждой находки — номер, источник и итог — строка плана с этим номером, «снята — причина» или «вопрос владельцу». Строка плана называет номера находок. «Разнесено» владельцу говорится, только когда число находок в отчёте равно числу строк реестра с итогом; полноту сверяет «Процесс» до сообщения. Остатки после прогона (ключи, роли, каталоги) — тоже находки, с хозяином-владельцем (решение владельца 10.11, аудит Fable: потеряно 28 из 64).

**Исполнение находок (решение владельца 10.11, после сверки «Процесса»: 64 из 271 — вне реестра).** У строки реестра два статуса: «итог» (куда запланирована) и «исполнено» — PR, «перенос в <версию>» по решению владельца или «снята — причина». PR, который закрывает находку, пишет в описании «Закрывает № …» по реестру версии; «релиз» при слиянии ставит номер PR в «исполнено». Перед каждым тегом (rc, minor, patch) «Процесс» сверяет реестр и план версии: нет номера с итогом «в плане» без «исполнено» и нет строки плана версии без PR или явного переноса; скрипт сопоставляет номера реестра, номера в плане и «Закрывает № …» в слитых PR. Независимые аудиторы подтверждают итог сверки. Расхождение — тег не ставится.

### Ветка релиза и hotfix

Защита `main` (решение владельца 29.10, ретро 1.5): в `main` попадает только PR, прямой push запрещён ruleset GitHub. Обязательные проверки ruleset и права обхода меняет только владелец; каждое изменение записывается строкой в этот раздел.

Пока `main` можно выпустить, patch идёт с `main`. При подготовке первой
ломающей правки 2.0 сначала создаётся ruleset защиты `release-1.x`, затем
ветка `release-1.x` от последнего тега 1.x, затем отдельным PR `tag.yml`,
`release.yml` (`verify-tag`), окружение `release` и `workflows_test.go`
расширяются на точное имя `release-1.x` (без wildcard). После этого
исправления 1.x идут через PR в эту ветку, тег ставится с неё.

Версия goreleaser зафиксирована в `ci.yml` и `release.yml` (`v2.18.3`); поднимать в обоих сразу.

Цепочка поставок: сторонние экшены закреплены по SHA коммита (версия — в
комментарии), базовые образы `Dockerfile` и `hadolint` — по digest; их
поднимает Dependabot (`.github/dependabot.yml`) отдельными PR. Тег можно
переписать в чужом репозитории, SHA и digest — нет. Job `goreleaser`
собирает без кэша Actions (`cache: false`): подписанный бинарь не берёт
объектные файлы из кэша, который мог записать другой запуск. У `GITHUB_TOKEN`
по умолчанию только `contents: read`, `checkout` не оставляет токен в
`.git/config`.

## Docker-образ MCP-сервера

Job `image` в `release.yml` после `ci` собирает образ, гоняет smoke-тест
(`initialize` по HTTP, версия сервера = тег) и публикует его в Artifact
Registry Cloud.ru: `<реестр>/evo:<версия>`, для стабильных тегов ещё и
`:latest` (`-rc.N` его не двигает). Нужны секреты репозитория
(Settings → Secrets and variables → Actions):

| Секрет | Что это |
|---|---|
| `CLOUDRU_AR_REGISTRY` | имя реестра (`<имя>` → `<имя>.cr.cloud.ru`) или полный хост |
| `CLOUDRU_AR_KEY_ID`, `CLOUDRU_AR_SECRET` | ключ доступа с правом push в этот реестр |

Без них job пишет notice «Образ не опубликован» и не падает: бинари
выпускаются всё равно. Сейчас секретов нет намеренно: образ не публикуется,
пока общий MCP-сервер не в плане (D32); собрать его можно из `Dockerfile`. Образ только `linux/amd64`; с 1.3.0 подписан cosign по digest (проверка — шаг 4).

## Документация

Справка по командам `docs/commands.md` генерируется из дерева команд;
после изменения команд, флагов или описаний инструментов:

```
go test ./internal/cli -run 'TestCommandsDoc|TestToolsDoc' -update-docs
```

`docs/tools.md` (каталог инструментов MCP) генерируется так же, из реестра
инструментов; оба теста идут в CI.

`TestAuthDoc_ListsEveryEnvVar` падает, если код читает переменную окружения,
не упомянутую в `docs/auth.md`.
