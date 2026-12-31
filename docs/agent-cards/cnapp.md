# evo: the `cnapp` group

Evolution Protection Platform findings, resources and exceptions.

<!-- Generated from the tool registry of evo: 'evo agent skill --group cnapp' prints it. -->

6 tools. Consent, exit codes and untrusted answers: the rules of the `evo` skill. The arguments of a tool: `evo tools describe <tool> --json`.

| Tool | Command | Does | Ids from |
|---|---|---|---|
| `cnapp_finding_list` | `evo cnapp finding-list` | reads |  |
| `cnapp_finding_get` | `evo cnapp finding-get` | reads | `id` ← `cnapp_finding_list` |
| `cnapp_resource_list` | `evo cnapp resource-list` | reads |  |
| `cnapp_resource_get` | `evo cnapp resource-get` | reads | `id` ← `cnapp_resource_list` |
| `cnapp_exception_list` | `evo cnapp exception-list` | reads |  |
| `cnapp_exception_get` | `evo cnapp exception-get` | reads | `id` ← `cnapp_exception_list` |

Filters of the lists (the rule of the `evo` skill): `cnapp_finding_list` — categories, resource_ids, rule_ids, services, severities, statuses; `cnapp_resource_list` — resource_types, services, states; `cnapp_exception_list` — resource_ids, rule_ids, statuses.
