# evo: the `deploy` group

<!-- Generated from the tool registry of evo: 'evo agent skill --group deploy' prints it. -->

9 tools. Consent, exit codes and untrusted answers: the rules of the `evo` skill. The arguments of a tool: `evo tools describe <tool> --json`.

| Tool | Command | Does | Ids from |
|---|---|---|---|
| `deploy` | `evo deploy` | creates: id in `vm_id`; deleted with `destroy` | `image` ← `image_list`, `image_id` ← `image_list` |
| `status` | `evo status` | reads |  |
| `list` | `evo deploy list` | reads |  |
| `logs` | `evo logs` | reads |  |
| `destroy` | `evo vm delete` | deletes; a repeat answers `already_deleted` |  |
| `deploy_plan` | `evo deploy plan` | reads | `image` ← `image_list` |
| `deploy_apply` | `evo deploy apply` | creates: id in `vm_id`; deleted with `destroy` |  |
| `open_ports` | `evo vpc open-ports` | changes |  |
| `close_ports` | `evo vpc close-ports` | deletes; a repeat answers `already_deleted` |  |

## Notes

- In a `deploy` preview, `port_rules` is an object with `status`, `source`, `rules` and `lines`. A checked rule names its action and cleanup outcome when reused. Only `status: not_checked` adds `reason`. Check in order for `project_boundary`, `invalid_vm_state` (destroying or error) and `compose_unreadable`. No published ports or an accessible update without a recorded group gives `not_applicable`. Otherwise check for `missing_parameters`, then `auth_or_permission` or `cloud_read_failed`. Never infer open ports from an unchecked preview. In a `destroy` preview by `vm_id` or `name`, `port_rules` remains an array of strings describing rules to delete or keep.
- `deploy` reaches the VM over SSH: outbound port 22 must be open from the machine evo runs on.
- `deploy` refuses the compose file of another deployment of its directory; the VM is `evo-<project_name>`: the project name of evo's configuration, else the directory's name.
- One `deploy` at a time in a directory: another answers `STATE_LOCKED`; wait for the first.
- The defaults of `deploy_plan` (flavor, zone, image) come from evo's configuration; the plan names what it picked (`auto` sizes by `cpu`/`ram_gb`/`disk_gb`, `manual` takes `flavor`/`zone`/`image`/`disk_type`). With `compose_file`, Astra, Alt and RED OS are refused; required `image_metadata` from `image_get` must be supplied. Opening `ports` without `cidr` opens them to the whole internet in the zone's shared security group.
- For `deploy_apply`, give the owner the relative `access_file` path when present and do not read the password file. Over HTTP, supply the owner’s public SSH key in `deploy_plan` (`ssh_key` or an image public-key metadata field). `wait=false` returns `creating` at once; `wait=true` waits for VM start (may exceed the client's tool timeout).
- `destroy` answers status `partial` (an error) when Cloud.ru accepted the deletion but did not confirm it, and over MCP `deleting` with `next_tool` when it still runs at ~45 s.
- `status` reports only the local deployment record and live VM state, not whether the deployed Compose app answers HTTP requests. To verify HTTP/TCP responses, run the local-only `evo verify` command or probe the VM's public IP and exposed ports from the operator's machine.
