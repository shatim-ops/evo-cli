### Изменено

- `evo deploy --help` и руководство объясняют, как формируется имя ВМ `evo-<project_name>`.
  Непустая переменная `CLOUDRU_PROJECT_NAME` имеет приоритет над `project_name` из `.evo.yaml`.
  Например, `project_name: Store API` даёт имя `evo-store-api`. Если имя проекта не задано,
  используется имя текущего каталога, и для каталога `shop` получится `evo-shop`.
