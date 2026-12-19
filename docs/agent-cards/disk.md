# evo: the `disk` group

<!-- Generated from the tool registry of evo: 'evo agent skill --group disk' prints it. -->

8 tools. Consent, exit codes and untrusted answers: the rules of the `evo` skill. The arguments of a tool: `evo tools describe <tool> --json`.

| Tool | Command | Does | Ids from |
|---|---|---|---|
| `list_disk_types` | `evo disk types` | reads |  |
| `disk_list` | `evo disk list` | reads |  |
| `disk_get` | `evo disk get` | reads | `disk_id` ← `disk_list` |
| `disk_create` | `evo disk create` | creates: id in `disk.id`; found with `disk_list`; deleted with `disk_delete` |  |
| `disk_attach` | `evo disk attach` | changes | `disk_id` ← `disk_list` |
| `disk_detach` | `evo disk detach` | changes | `disk_id` ← `disk_list` |
| `disk_resize` | `evo disk resize` | changes | `disk_id` ← `disk_list` |
| `disk_delete` | `evo disk delete` | deletes; a repeat answers `already_deleted` | `disk_id` ← `disk_list` |

Filters of the lists (the rule of the `evo` skill): `disk_list` — zone, state, name, attached, type, bootable, ids, states.

## Notes

- `disk_get` takes a disk_id UUID. It reads one disk card, after checking project membership on a restricted server. Missing facts appear in not_checked. A reported false flag and an empty vms list are known values.
- `disk_delete`: live disk asks for consent (1 DELETE); `deleting` returns `status=deleting` (`already_deleting=true`, 0 DELETE, no prompt); `deleted` or absent returns `already_deleted` (0 DELETE, no prompt).
