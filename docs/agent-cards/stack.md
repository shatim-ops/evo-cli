# evo: the `stack` group

<!-- Generated from the tool registry of evo: 'evo agent skill --group stack' prints it. -->

4 tools. Consent, exit codes and untrusted answers: the rules of the `evo` skill. The arguments of a tool: `evo tools describe <tool> --json`.

| Tool | Command | Does | Ids from |
|---|---|---|---|
| `stack_plan` | `evo stack plan` | reads |  |
| `stack_apply` | `evo stack apply` | changes |  |
| `stack_status` | `evo stack status` | advances the running stack: its next steps create the resources approved in stack_apply; on a --read-only server only shows it |  |
| `stack_destroy` | `evo stack destroy` | changes |  |

## Notes

- `access_files` lists local VM access files by step. Give these paths to the owner and do not read the password files. Poll `stack_status` with the same job ID to recover them.
