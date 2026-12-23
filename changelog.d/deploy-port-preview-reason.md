### Добавлено

- В превью `deploy` статус `not_checked` теперь сопровождается причиной.
  В MCP её код доступен в `port_rules.reason`, в `evo deploy --dry-run --json` —
  в `preview.details.port_rules.reason`. В терминале рядом с кодом выводится
  пояснение. Для других статусов формат ответа не изменился.
