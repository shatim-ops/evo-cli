### Изменено

- **Покрытие мирами состояний спецификации для всех изменяющих инструментов (`stateWorldsPendingShipped`: 44 → 0).**
  Добавлены табличные тесты «состояние из `scripts/api-contract-states.json` → ответ мира»
  (`internal/tools/states_worlds_*_test.go`) для всех 44 оставшихся инструментов
  (Artifact Registry, Certificate Manager, Secret Manager, NLB, диски и порты Compute,
  Floating IP, SNAT, подсети, статические маршруты VPC, жизненный цикл ВМ,
  Managed Kubernetes и DBaaS Kafka/Redis/PostgreSQL) с прогоном реальных обработчиков
  при `confirmed=false` и `confirmed=true`. Убывающий список
  `stateWorldsPendingShipped` в `internal/tools/states_spec_test.go` очищен до 0.
