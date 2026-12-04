### Добавлено

- **`evo agent setup --client opencode` и вывод схемы MCP в `--print`** (#2055, #2056).
  Команда записывает локальный или удалённый сервер `evo` в секцию
  `mcp.servers.evo` файла `opencode.json` или уже существующего `opencode.jsonc`
  проекта и пользователя (`~/.config/opencode/`), поддерживает `--skill`
  (`AGENTS.md` и `~/.config/opencode/AGENTS.md`) и сообщает об автоматическом
  перечитывании настроек OpenCode. Флаг `--print json|toml` теперь работает и
  без `--client`, а справка `evo agent setup --help`, подсказки вывода и
  `docs/agent-setup.md` дают схему перевода полей для клиентов с другим
  форматом настроек.
