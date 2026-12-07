### Добавлено

- `evo vpc interfaces` и `list_interfaces` показывают сетевые интерфейсы проекта, включая свободные (не привязанные к ВМ), с фильтрами `state`, `states`, `name`, `free`, `vm_id`, `subnet_id`, `security_group_id` и `ids`. Только чтение.
- `evo vpc interface-get <interface-id>` и `interface_get` показывают карточку сетевого интерфейса по UUID: владелец (ВМ или свободен), подсеть, IP-адрес (приватный для `regular` или публичный для `direct_ip`), floating IP, тип, признак `primary`, состояние, группы безопасности и разрешённые пары адресов (`allowed_address_pairs`). При `--allow-project` поиск ограничен разрешённым проектом и не раскрывает чужие проекты (`NOT_FOUND`).
