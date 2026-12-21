#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
# SPDX-License-Identifier: Apache-2.0
# shellcheck disable=SC2016 # jq variables in single-quoted programs.

# A complete collection, including its page boundaries and item identities.
# 'offset' is Compute pagination, 'none' is an unpaged service. Other modes
# name the service's continuation query parameter. Identity and row predicates
# are fixed jq programs in the calls below. Bodies and tokens stay in tmp.
contract_list() {
  local name=$1 base=$2 field=$3 mode=$4 identity=${5:-.id} check=${6:-true}
  local page=0 count=0 n next url token='' total='' reported predicate finished=false
  local file=$tmp/page rows=$tmp/rows ids=$tmp/ids separator='?' rc
  local scope=()
  [[ $base != *'?'* ]] || separator='&'
  : >"$rows"; : >"$ids"; : >"$tmp/tokens"
  while (( page < 100 )); do
    url=$base
    if [[ $mode == offset ]]; then
      url+="${separator}offset=$count&limit=100"
    elif [[ -n $token ]]; then
      url+="${separator}$mode=$token"
    fi
    page=$((page+1))
    scope=()
    if [[ $page == 1 && ( $name == org_projects || $name == org_quotas ) ]]; then scope=(--org-first-page); fi
    probe required "$name" "$url" 'type == "object" or type == "array"' "$file" ${scope[@]+"${scope[@]}"} || {
      rc=$?
      if [[ $rc == 3 && ${REQUIRE_NONEMPTY:-false} == false ]]; then return 0; fi
      return 1
    }
    # Compute and audit also support a bare array. grpc-gateway may omit
    # an empty repeated field. An explicit null is always a broken page.
    if ! jq -ce --arg k "$field" --arg m "$mode" --arg contract "$name" '
      if type == "array" and ($m == "offset" or $contract == "audit_events") then .
      elif type != "object" then error("object")
      elif $contract == "audit_events" then
        if has("logs") == has("events") then error("audit collection")
        elif has("logs") then .logs else .events end
      elif has($k) then .[$k]
      elif $m != "offset" and (keys - ["nextPageToken","next_page_token"] | length == 0) then []
      else error("collection") end
      | arrays | select(all(.[]; type == "object"))' "$file" >"$tmp/items"; then break; fi
    if ! jq -e --arg vm "${contract_vm:-}" --arg contract "$name" "
      def text: type == \"string\" and length > 0;
      def uuid: type == \"string\" and test(\"^[a-fA-F0-9]{8}(-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}$\");
      all(.[]; (($identity) | text or
        (. == null and (\$contract == \"billing_consumption\" or \$contract == \"audit_events\"))) and ($check))
    " "$tmp/items" >/dev/null 2>&1; then break; fi
    n=$(jq length "$tmp/items") || return 1
    jq -c ".[] | ($identity) | select(. != null)" "$tmp/items" >"$tmp/page_ids" || return 1
    jq -es 'length == (unique | length)' "$tmp/page_ids" >/dev/null || break
    if [[ $mode != offset ]]; then
      # URI-encode before storing a token in shell text or a query string.
      next=$(jq -er 'if type == "array" then ""
        elif has("nextPageToken") and has("next_page_token") then error("ambiguous token")
        elif has("nextPageToken") then .nextPageToken
        elif has("next_page_token") then .next_page_token else "" end |
        strings | @uri' "$file") || break
      if [[ -n $next ]] && grep -Fqx -- "$next" "$tmp/tokens"; then break; fi
      # AR returns a fresh cursor and repeats the last registries at EOF.
      # The Organization project list can finish with an empty cursor page.
      if [[ $name == registries || $name == org_projects ]] && (( n == 0 )); then finished=true; break; fi
      if [[ $name == registries && -n $next && $page -gt 1 ]] &&
        jq -es --slurpfile previous "$ids" '(. - $previous) == []' "$tmp/page_ids" >/dev/null; then
        finished=true
        break
      fi
    fi
    cat "$tmp/page_ids" >>"$ids" || return 1
    jq -c '.[]' "$tmp/items" >>"$rows" || return 1
    if [[ $mode == offset ]]; then
      jq -e --argjson count "$count" 'if type == "array" then true else
        ((has("offset")|not) or .offset == $count) and ((has("limit")|not) or .limit == 100)
        and ((has("total")|not) or (.total | type == "number" and floor == . and . >= 0)) end' "$file" >/dev/null || break
      reported=$(jq -r 'if type == "object" and has("total") then .total else "" end' "$file") || break
      if (( page == 1 )); then total=$reported; fi
      [[ $total == "$reported" ]] || break
      if jq -e 'type == "array"' "$file" >/dev/null; then
        if [[ $page != 1 || $name == compute_tasks || $name == vm_tasks ]]; then break; fi
        count=$n
        finished=true
        break
      fi
      (( n <= 100 )) || break
      if [[ ( $name == compute_tasks || $name == vm_tasks ) && -z $total ]]; then break; fi
    fi
    count=$((count+n))
    if [[ $mode == offset ]]; then
      if [[ -n $total ]]; then
        (( count <= total )) || break
        if (( count == total )); then finished=true; break; fi
        (( n > 0 )) || break
      elif (( n < 100 )); then finished=true; break
      fi
    else
      if [[ -z $next ]]; then finished=true; break; fi
      [[ $mode != none && $n != 0 ]] || break

      printf '%s\n' "$next" >>"$tmp/tokens"
      token=$next
    fi
  done
  # Only an explicitly verified terminal page can complete a collection.
  predicate=false
  if [[ $finished == true ]]; then
    if jq -es 'length == (unique | length)' "$ids" >/dev/null &&
       { [[ ${REQUIRE_NONEMPTY:-false} == false ]] || (( count > 0 )); }; then predicate=true; fi
  fi
  printf '%s http=200 pages=%d items=%d nonempty=%s predicate=%s\n' "$name" "$page" "$count" \
    "$(( count > 0 ))" "$predicate" | redact
  [[ $predicate == true ]]
}

cluster_upgrade_card() {
  local m=$1 p=$2 cluster=$3
  probe required k8s_upgrade "$m/clusters/$(jq -rn --arg id "$cluster" '$id|@uri')?$p" \
      '(if has("cluster") then .cluster else . end) | .id == $id and (.controlPlane.version | type == "string" and length > 0) and
      (.versionUpgrade.availableVersions | type == "array" and all(.[]; type == "string" and length > 0))' \
      "$tmp/cluster" --arg id "$cluster" || return 1
  printf 'k8s_upgrade http=200 items=%s predicate=true\n' "$(jq '(.cluster // .).versionUpgrade.availableVersions | length' "$tmp/cluster")"
}

release_contracts() (
  set -euo pipefail
  umask 077
  local tmp c p m contract_vm resource start end cluster task_fields
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  c=https://compute.api.cloud.ru/api/v1
  p="project_id=$PROJECT"
  m=https://mk8s.api.cloud.ru/v3

  contract_list vm_list "$c/vms?$p" items offset
  contract_vm=$(jq -sr '.[0].id // empty' "$tmp/rows")
  if [[ -n $contract_vm ]]; then
    task_fields='(.id|uuid) and (.entity_id|uuid) and .entity_type == "vm" and all(.name,.status,.created_time; text)'
    contract_list compute_tasks "$c/tasks?$p&entity_type=vm" items offset '.id|ascii_downcase' "$task_fields"
    contract_list vm_tasks "$c/tasks?$p&entity_type=vm&entity_id=$(jq -rn --arg v "$contract_vm" '$v|@uri')" items offset '.id|ascii_downcase' \
      "$task_fields"' and ((.entity_id | ascii_downcase) == ($vm | ascii_downcase))'
  else
    printf 'compute_tasks prerequisite=false\n'
  fi
  contract_list network_interfaces "$c/interfaces?$p" items offset '.id|ascii_downcase' \
    '(.id|uuid) and (.security_groups | type == "array" and all(.[]; (.id|uuid) and (.name|text) and (.state|text))) and
    all(.vm,.floating_ip; . == null or (type == "object" and (.id|uuid))) and
    (.subnet == null or (.subnet|type == "string" or (type == "object" and (.id|uuid)))) and
    (.primary == null or (.primary|type == "boolean")) and
    (.allowed_address_pairs == null or (.allowed_address_pairs | type == "array" and all(.[]; (.ip_address|text) and (.mac_address|text))))'
  for resource in disks images backups subnets security-groups nat-gateways; do
    contract_list "d122_$resource" "$c/$resource?$p" items offset
  done
  contract_list public_images "$c/images" items offset
  contract_list k8s_clusters "$m/clusters?$p" clusters pageToken
  cluster=$(jq -sr '.[0].id // empty' "$tmp/rows")
  if [[ -n $cluster ]]; then
    cluster_upgrade_card "$m" "$p" "$cluster"
  fi
  REQUIRE_NONEMPTY=true contract_list upgrade_catalogue "$m/productConfiguration?projectId=$PROJECT" channels none '.channel' \
    '(.availableVersions | type == "array" and length > 0 and all(.[]; text))'
  contract_list k8s_addons "$m/addons?projectId=$PROJECT&pageSize=100" addons pageToken .name
  contract_list vpcs "https://vpc.api.cloud.ru/v1/vpcs?$p" vpcs pageToken
  contract_list dns_public_zones "https://dns.api.cloud.ru/v1/publicZones?$p" zones pageToken
  contract_list dns_private_zones "https://dns.api.cloud.ru/v1/privateZones?$p" zones pageToken .id \
    '(has("linkedVpcIds") != has("linked_vpc_ids")) and
     ((if has("linkedVpcIds") then .linkedVpcIds else .linked_vpc_ids end) |
       type == "array" and all(.[]; text) and length == (unique | length))'
  contract_list pg_clusters "https://postgresql.api.cloud.ru/v1/clusters?$p" clusters page_token
  contract_list kafka_clusters "https://kafka.api.cloud.ru/v1/clusters?product_type=kafka&$p&page_size=50" clusters page_token
  contract_list redis_clusters "https://redis.api.cloud.ru/v1/clusters?$p&page_size=100" clusters page_token
  contract_list lb_list "https://nlb.api.cloud.ru/v2/networkLoadBalancers?$p" balancers page_token
  contract_list tg_list "https://nlb.api.cloud.ru/v2/targetGroups?$p" target_groups page_token
  contract_list registries "https://ar.api.cloud.ru/v1/registries?projectId=$PROJECT" registries pageToken '(.id // .name)'
  contract_list containers "https://containers.api.cloud.ru/v2/containers?projectId=$PROJECT" data pageToken '(.id // .name)'
  contract_list certificates "https://certificatemanager.api.cloud.ru/v1/certificate?projectId=$PROJECT" certificates none
  contract_list secrets "https://secretmanager.api.cloud.ru/v2/secret?projectId=$PROJECT&depth=-1" secrets none
  start=$(date -u -d yesterday +%Y-%m-%dT00:00:00Z)
  end=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  contract_list audit_events "https://audit.api.cloud.ru/events/list/$PROJECT?start=$start&end=$end&limit=100" logs nextPageToken '.id' '(length > 0)'
  contract_list billing_consumption "https://organization.api.cloud.ru/v2/consumption?project_ids=$PROJECT&start_date=$start&end_date=$end&page_filter.page_size=1000" consumptions page_filter.page_token .id '(length > 0)'
  contract_list org_projects "https://organization.api.cloud.ru/v3/projects" projects page_token
  contract_list org_quotas "https://organization.api.cloud.ru/v3/quotas/usages?page_size=200&subject_type_codes=QUOTA_SUBJECT_TYPE_PROJECT&subject_ids=$PROJECT" usages page_token \
    '[.customer_id,.subject_type_code,.subject_id,.resource_type_code]|tojson' '(.resource_type_code | text)'
)
