# evo: the `vm` group

<!-- Generated from the tool registry of evo: 'evo agent skill --group vm' prints it. -->

11 tools. Consent, exit codes and untrusted answers: the rules of the `evo` skill. The arguments of a tool: `evo tools describe <tool> --json`.

| Tool | Command | Does | Ids from |
|---|---|---|---|
| `provision` | `evo vm create` | creates: id in `vm_id`; found with `vm_list`; deleted with `destroy` | `image` ← `image_list`, `image_id` ← `image_list` |
| `vm_get` | `evo vm get` | reads | `vm_id` ← `vm_list` |
| `vm_history` | `evo vm history` | reads |  |
| `vm_console` | `evo vm console` | reads | `vm_id` ← `vm_list` |
| `vm_start` | `evo vm start` | changes | `vm_id` ← `vm_list` |
| `vm_stop` | `evo vm stop` | changes | `vm_id` ← `vm_list` |
| `vm_reboot` | `evo vm reboot` | changes | `vm_id` ← `vm_list` |
| `vm_resize` | `evo vm resize` | changes | `vm_id` ← `vm_list` |
| `vm_list` | `evo vm list` | reads |  |
| `list_zones` | `evo vm zones` | reads |  |
| `list_flavors` | `evo vm flavors` | reads |  |

Filters of the lists (the rule of the `evo` skill): `vm_list` — zone, state, name, flavor, public_ip, images, ids, states; `list_flavors` — name, cpu, ram, share, zone, gpu, spot.

## Notes

- `provision` creates a bare VM. For docker-compose: use 'deploy'.
- Keep the same working directory across calls. Preserve state_dir (key, state) for this VM.
- Give the owner the relative `access_file` path when present and do not read the password file. Over HTTP, supply the owner’s public SSH key in the image’s key field.
- `provision` fills SSH key, VM name, login and password, refuses missing image/region or undeclared `image_metadata`, and opens `ports` in the zone's shared security group (omitted `cidr` opens to the whole internet; `destroy` deletes evo's rules).
- `provision` `wait`: omitted returns `creating` after ~45 s over MCP and waits in CLI; `wait=false` returns `creating` at once; `wait=true` waits for VM start (may exceed the client's tool timeout).
- `vm_get` returns the VM’s reported flavor ID and name. By UUID, light=true takes one VM read on an unrestricted server. Consult not_checked for skipped network details.
