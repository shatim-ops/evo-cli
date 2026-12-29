### Миграция

- **Отказ в доступе к квотам организации**. При HTTP 403 на первой странице
  `evo org quotas` и `evo tools call org_quotas` раньше возвращали код 0,
  `status: unavailable` и пустой список квот. В MCP `org_quotas` возвращал
  `isError: false`. Теперь команды завершаются с кодом 5, а MCP возвращает
  `isError: true` и `reason: API_ERROR`. В скриптах вместо проверки
  `status == "unavailable"` обрабатывайте код выхода 5. При `--json`
  проверяйте в stderr поля
  `error.reason == "API_ERROR"` и `error.details.http_status == 403`.
