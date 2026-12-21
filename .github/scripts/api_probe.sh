#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
# SPDX-License-Identifier: Apache-2.0

redact() { sed -E -f "$GITHUB_WORKSPACE/.github/scripts/redact.sed"; }

# The runner interprets workflow commands one line at a time.
mask_value() {
  local value=${1//'%'/'%25'}
  value=${value//$'\r'/'%0D'}
  printf '::add-mask::%s\n' "${value//$'\n'/'%0A'}"
}

# Exploratory filters may select names, keys, messages or entire collections.
# Only project fixed counters, types and boolean observations to the public log.
observation() {
  jq -cs '
    def known_fields:
      ["id","name","project_id","projectId","items","total","offset","limit","status","state","type",
       "clusters","events","logs","zones","vpcs","flavors","tags","version","k8sVersion","channels",
       "availableVersions","versionUpgrade","controlPlane","nodePools","flavorId","cpu","ram","purpose",
       "linkedVpcIds","linked_vpc_ids","security_groups","availability_zone","availability_zones",
       "subnet_ids","controller_spec","subnet_id","networkConfiguration","interfaces","vm","subnet",
       "floating_ip","remote_console_url","remote_console_ws","disks","backup","resource_type","resource",
       "next_page_token","nextPageToken","code","message","default","enabled","created_time","metadata_fields"];
    def public_keys: [flatten[] | strings | select(. as $s | known_fields | index($s) != null)] | unique;
    def counts: IN("n","total","pages","items","with_time","with_tags_field","tagged",
      "disks","tags","metadata_fields","egress","visible_in_project","with_subnet_ids","with_subnet_id",
      "with_controller_spec","with_zone","without_vpc","with_min","with_max","flavors_with_unavailable_zone",
      "flavors","technical","not_created","sold_out","by_name","by_flavor_id","by_any_field","state_available",
      "by_zone_id","by_zone_name","evo_detached","names","duplicated_names","duplicates_across_zones",
      "duplicates_in_one_zone","gpu","spot","spot_field","zones_field","subnet_address","vpc_id",
      "default_gateway","dns_servers","vm","interface","nat_gateway","mounts","dns_n","schema_len");
    def flags: IN("next","complete","granted","has_message","has_customer_id","has_amount","has_amount_nds",
      "project_id_matches","newest_first","oldest_first","project","image","subnet_ids","subnet_id",
      "controller_spec","remote_console_url","remote_console_ws","vnc_url","is_serial_ready","has_balance",
      "image_charged","mkp_image_charged","custom_image_charged","total_positive","placement_group",
      "ready","has_error","ratio_available","price_matches","has_shared","has_mounts","attached","evo",
      "has_default","has_routed","has_nat_key","default_name","boot_name","shared","bootable","has_backup","has_q","has_max","default","routed","has_dns","iface");
    def projection: with_entries(select(
      ((.key | counts) and (.value | type == "number" and . >= 0 and floor == .)) or
      ((.key | flags) and (.value | type == "boolean"))));
    def zone_counts:
      if (.zones | type) == "array" then {zones: [.zones[0:10][] | objects | projection | select(length > 0)]}
      else {} end;
    def field_list: IN("top","item","keys","fields","item_keys","versions","vpc_keys","zone_keys","disk_keys");
    if length != 1 then error("shape") else .[0] end |
    {type: type} +
    if type == "array" then {items: length, fields: public_keys, samples: [.[0:10][] | objects | projection | select(length > 0)]}
    elif type == "boolean" then {predicate: .}
    elif type == "object" then projection + zone_counts +
      with_entries(select((.key | field_list) and (.value | type == "array")) | .value |= public_keys)
    else {} end' 2>/dev/null || echo '{"error":"invalid_json"}'
}

# Each name is a contract label from the workflow. The response never supplies it.
probe() {
  if [[ $1 == required ]]; then
    shift
    required_page "$@"
    return
  fi
  local name=$1 url=$2 filter=$3 auth=${4:-bearer} code body result
  local headers=()
  [[ $auth == none ]] || headers=(-H "Authorization: Bearer $TOKEN")
  body=$(mktemp)
  if code=$(curl -q --globoff --connect-timeout 5 --max-time 25 -s -o "$body" -w '%{http_code}' "${headers[@]}" -- "$url"); then
    result=$(jq -c "$filter" "$body" 2>/dev/null | observation) || result='{"error":"filter"}'
  else
    result='{"error":"transport"}'
  fi
  rm -f "$body"
  printf '%s http=%s %s\n' "$name" "${code:-000}" "$result" | redact
}

# Require a complete GET, exactly one JSON document and exactly one true result.
# The caller owns the temporary file and uses it to follow service-specific pages.
required_page() {
  local name=$1 url=$2 predicate=$3 file=$4
  shift 4
  local code error='' org_scope=false
  if [[ ${1:-} == --org-first-page ]]; then org_scope=true; shift; fi
  code=$(curl -q --globoff --connect-timeout 5 --max-time 25 -s --max-filesize 16777216 \
    -D "$file.headers" -o "$file" -w '%{http_code}' -H "Authorization: Bearer $TOKEN" -- "$url") || error=transport
  if [[ -z $error ]]; then
    if [[ $org_scope == true ]]; then
      case "$name:$code" in
        org_projects:400|org_projects:403|org_projects:404|org_quotas:403)
          printf '%s http=%s prerequisite=false predicate=false\n' "$name" "$code" | redact
          return 3 ;;
      esac
    fi
    if [[ $code != 200 ]]; then error=http
    elif grep -qi '^content-range:' "$file.headers"; then error=partial
    elif ! jq -es "$@" "length == 1 and (.[0] | [$predicate] == [true])" "$file" >/dev/null 2>&1; then error=predicate
    fi
  fi
  if [[ -n $error ]]; then
    printf '%s http=%s error=%s predicate=false\n' "$name" "${code:-000}" "$error" | redact
    return 1
  fi
}
