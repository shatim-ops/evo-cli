### Исправлено

- **Идемпотентность удаления в состоянии `deleting` / `DELETED`.**
  `evo vpc fip-release` / `release_floating_ip` (по `id` и по `ip_address`) и
  `evo disk delete` / `disk_delete` для ресурсов в состоянии `deleting`, а
  также `evo vpc route-delete` / `vpc_route_delete` для маршрутов в состоянии
  `DELETED` / `ROUTE_STATUS_DELETED` и `DELETING` / `ROUTE_STATUS_DELETING`
  теперь завершаются с кодом `0` и ответом `already_deleting` /
  `already_deleted` без вопроса о согласии и без отправки лишнего
  `DELETE`-запроса (при совпавшей активной квитанции удаления маршрута ответ
  `already_deleting` также сохраняет `operation_id` и `next_tool`).
- **Честный ответ при потере соединения на `DELETE`.**
  Если клиент Compute повторяет `DELETE` после обрыва соединения и повторный
  запрос получает `404`, `evo` больше не отвечает, что ресурс «не существовал»
  (`already_deleted`), а сообщает о потере ответа (`API_UNREACHABLE`), после
  чего повторный вызов подтверждает удаление без лишней записи.
