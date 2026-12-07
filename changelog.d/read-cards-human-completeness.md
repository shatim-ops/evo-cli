### Изменено

- В текстовом выводе CLI команд чтения теперь отображаются все значимые поля ответа: ОС, статус, дата создания и группы обязательных полей в карточке `evo image get`, признак платности в `evo k8s addon-versions`, список категорий для `--category` в `evo k8s addons`, доступность проекту и платность в `evo marketplace list`, зоны в `evo vm flavors`, минимальный размер диска в `evo pg specs`, активный проект в `evo project list` (в том числе при пустом списке), проект и пользователь SSH в `evo status`, а также метаданные запроса (`project`, `match`, `format`) в `stderr` для `evo metrics scrape` без изменения вывода Prometheus в `stdout`.

### Исправлено

- Карточки чтения `*_get` (`ar_get`, `backup_get`, `ca_get`, `cert_get`, `dns_record_get`, `dns_zone_get`, `image_get`, `k8s_get`, `k8s_nodepool_get`, `kafka_get`, `lb_get`, `redis_get`, `secret_get`, `tg_get`, `vm_get`, `vpc_get`) отклоняют пустые/пробельные селекторы и некорректные UUID с кодом `USAGE` до обращения к API.
- В ответах `vm_get`, `backup_get` и `k8s_nodepool_get` все строковые поля из облака (`state`, `private_ip`, `public_ip`, `last_restore_time`, `resource_id`, `resource_type`, `status`, `disk_type`, `nodes_subnet_id`, `security_group_id`, `upgrade_versions`) помечены в `_untrusted`.
