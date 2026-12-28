# evo: the `wf` group

Workflow Studio applications, pipelines and runs.

<!-- Generated from the tool registry of evo: 'evo agent skill --group wf' prints it. -->

13 tools. Consent, exit codes and untrusted answers: the rules of the `evo` skill. The arguments of a tool: `evo tools describe <tool> --json`.

| Tool | Command | Does | Ids from |
|---|---|---|---|
| `wf_app_list` | `evo wf app-list` | reads |  |
| `wf_app_get` | `evo wf app-get` | reads | `id` ← `wf_app_list` |
| `wf_app_create` | `evo wf app-create` | Create and auto-deploy an app. May be billable. Delete with `wf_app_delete`. Starts a build and deployment immediately. The app may be published and resources may incur charges. | `repository_id` ← `repo_git_list` |
| `wf_app_update` | `evo wf app-update` | Update an app and branch. Each repeat starts a new deployment. May be billable. Starts a new build and deployment of branch {branch}. Resources may incur charges. | `id` ← `wf_app_list` |
| `wf_app_delete` | `evo wf app-delete` | Delete an app. The application will become unavailable. | `id` ← `wf_app_list` |
| `wf_app_deploy` | `evo wf app-deploy` | Deploy an app. On the first 404, retry wf_run_get after one second. Do not repeat POST. Each repeat starts a new deployment. May be billable. Starts deployment. A done run does not prove readiness, check app-get. | `id` ← `wf_app_list` |
| `wf_app_deployments` | `evo wf app-deployments` | reads | `app_id` ← `wf_app_list` |
| `wf_pipeline_list` | `evo wf pipeline-list` | reads |  |
| `wf_pipeline_get` | `evo wf pipeline-get` | reads | `id` ← `wf_pipeline_list` |
| `wf_pipeline_run` | `evo wf pipeline-run` | Run a pipeline. On the first 404, retry wf_run_get after one second. Do not repeat POST. Each repeat starts a new run. May be billable. Starts the specified branch. Check app readiness with app-get. | `id` ← `wf_pipeline_list` |
| `wf_run_list` | `evo wf run-list` | reads | `pipeline_id` ← `wf_pipeline_list` |
| `wf_run_get` | `evo wf run-get` | reads | `id` ← `wf_run_list` |
| `wf_run_stop` | `evo wf run-stop` | Stop a run. Stops the run. Completed steps are not rolled back. | `id` ← `wf_run_list` |

Filters of the lists (the rule of the `evo` skill): `wf_app_list` — search, space_id; `wf_pipeline_list` — search, type.
