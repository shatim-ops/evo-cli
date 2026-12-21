#!/usr/bin/env bash
# Публичная форма калькулятора P50. Имена полей берутся из словаря,
# значения заменяются типами. У списка показываем число и форму элемента.
json_shape() {
  local shape
  if shape=$(jq -sc '
    def sh:
      if type == "object" then
        with_entries(select(.key as $k |
          ["product", "price", "unit", "items", "products", "prices", "currency", "note"] | index($k))
          | .value |= sh)
      elif type == "array" then if length == 0 then [] else [length, (.[0] | sh)] end
      elif type == "number" then "число"
      elif type == "string" then "строка"
      else type end;
    if length == 1 then .[0] | sh else error("json") end' 2>/dev/null); then
    printf '%s' "${shape:0:1500}"
  else
    printf 'не JSON'
  fi
}
