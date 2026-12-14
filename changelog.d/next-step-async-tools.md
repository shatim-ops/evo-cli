### Миграция

- **Ответ Container Apps HTTP 200 с непустым `op.Error` в `evo ca deploy` и MCP `ca_deploy` (D136).**
  Было: при ответе Container Apps с HTTP 200 и непустым объектом ошибки операции (`op.Error`) команды `evo ca deploy` и MCP `ca_deploy` возвращали ложный успех (`status: deploying`, код выхода 0 в CLI; `isError: false` в MCP).
  Стало: `evo ca deploy` и MCP `ca_deploy` возвращают `reason: API_ERROR` (код выхода 5 в CLI; `isError: true`, `reason: API_ERROR` в MCP); успешные ответы с `operation_id` и без `op.Error` сохраняют `status: deploying` (код выхода 0).
  Что поменять: в скриптах и MCP обрабатывать `API_ERROR` (код выхода 5 в CLI; `isError: true`, `reason: API_ERROR` в MCP) как отказ развёртывания и проверять состояние приложения через `evo ca get` / `ca_get`.

### Добавлено

- Асинхронные инструменты `ca_deploy`, `cert_issue_le`, `cert_renew`, `image_create` и `vpc_route_delete` возвращают машинный следующий шаг (`next_tool` и `next_args` без `confirmed`) для отслеживания операции или состояния ресурса.

### Исправлено

- При восстановлении созданного ресурса из списка после пустого или потерянного ответа на создание ответ со статусом `creating` включает `next_tool` и `next_args` для чтения состояния ресурса с маркировкой данных облака в `_untrusted`.
- При повторе асинхронного создания (включая `ca_deploy`, `image_create`, восстановленные из списка `cert_issue_le` и `k8s_add_nodepool`), пока ресурс ещё не появился в списке, повторный вызов использует разрешённый инструмент списка (`ca_list`, `image_list`, `cert_list`, `k8s_nodepools`) без повторного создания ресурса; пустые или пробельные идентификаторы в ответах `image_create` и `vpc_route_delete` обрабатываются как отсутствующие, не формируют некорректный следующий шаг и защищают повтор `vpc_route_delete` от второго `DELETE`.
