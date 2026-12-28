# evo: the `repo` group

Evolution Repo Git repositories.

<!-- Generated from the tool registry of evo: 'evo agent skill --group repo' prints it. -->

4 tools. Consent, exit codes and untrusted answers: the rules of the `evo` skill. The arguments of a tool: `evo tools describe <tool> --json`.

| Tool | Command | Does | Ids from |
|---|---|---|---|
| `repo_git_list` | `evo repo git-list` | reads |  |
| `repo_git_get` | `evo repo git-get` | reads | `id` ← `repo_git_list` |
| `repo_git_create` | `evo repo git-create` | Create a Git repository. May be billable. Delete with `repo_git_delete`. Creates type=git without user_id. The service sets default visibility. |  |
| `repo_git_delete` | `evo repo git-delete` | Delete a Git repository permanently. Permanently deletes branches and commit history. | `id` ← `repo_git_list` |

Filters of the lists (the rule of the `evo` skill): `repo_git_list` — search.
