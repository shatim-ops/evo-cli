// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
)

// Independent provider declarations. No gateway or registry imports.
func ledgerList(v Variant) message {
	var tools []message
	for _, name := range []string{"entry.list", "entry.get", "entry.create", "entry.update", "entry.run", "entry.delete"} {
		required := []string{"project_id"}
		props := message{"project_id": message{"type": "string"}}
		switch name {
		case "entry.list":
			props["state"] = message{"type": "string"}
			props["limit"] = message{"type": "integer"}
			props["page_token"] = message{"type": "string"}
		case "entry.create":
			required = append(required, "name")
			props["name"] = message{"type": "string"}
			props["settings"] = message{"type": "object"}
			props["tags"] = message{"type": "array", "items": message{"type": "string"}}
			props["access_code"] = message{"type": "string"}
		default:
			required = append(required, "id")
			props["id"] = message{"type": "string"}
			if name == "entry.update" {
				props["name"] = message{"type": "string"}
				props["amount"] = message{"type": "integer"}
				props["active"] = message{"type": "boolean"}
			}
		}
		if v.Drift == Schema {
			delete(props, "project_id")
		}
		tools = append(tools, message{"name": name, "inputSchema": message{"type": "object", "additionalProperties": false, "properties": props, "required": required}})
	}
	return message{"tools": tools}
}

var attemptID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func (w *World) ledgerCall(rw http.ResponseWriter, r *http.Request, id json.RawMessage, subject, connection, name string, raw json.RawMessage, attempt string, v Variant) {
	var args message
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&args) != nil {
		rpcError(rw, id, -32602, "Invalid params")
		return
	}
	if v.ObserveLedger != nil {
		v.ObserveLedger(name, raw)
	}
	write := false
	switch name {
	case "entry.get", "entry.list":
		if w.interrupt(rw, r, id, Variant{Fault: v.ReadFault}) {
			return
		}
	case "entry.create", "entry.update", "entry.run", "entry.delete":
		write = true
		w.mu.Lock()
		w.counts.Mutations++
		w.counts.LastAttempt = attempt
		w.counts.LastMutationID, _ = strconv.Atoi(string(id))
		w.mu.Unlock()
		if !attemptID.MatchString(attempt) {
			rpcError(rw, id, -32602, "Missing attempt")
			return
		}
		if v.BeforeMutation != nil {
			v.BeforeMutation()
		}
		if w.interrupt(rw, r, id, Variant{Fault: v.MutationFault, Delay: v.MutationDelay}) {
			return
		}
		if v.MutationHTTP != 0 {
			rw.WriteHeader(v.MutationHTTP)
			_, _ = rw.Write([]byte(v.ProviderText))
			return
		}
	default:
		rpcError(rw, id, -32602, "Unknown operation")
		return
	}
	project, _ := args["project_id"].(string)
	if !evaluate(subject, connection, project) || !write && v.HideReads || v.Reject == "not_found_or_hidden" && write {
		ledgerAbsent(rw, id, v)
		return
	}
	if write && v.Reject != "" {
		ledgerReply(rw, id, message{"isError": true, "content": []message{}, "_meta": message{"cloud.ru/outcome": "rejected_before_effect", "cloud.ru/reason": v.Reject}}, v)
		return
	}
	out := w.applyLedger(subject, project, name, args, v.DeferDelete)
	if out == nil {
		ledgerAbsent(rw, id, v)
		return
	}
	if write {
		if w.interrupt(rw, r, id, Variant{Fault: v.AfterWrite}) {
			return
		}
		if v.AfterStatus != 0 {
			rw.WriteHeader(v.AfterStatus)
			_, _ = rw.Write([]byte(v.ProviderText))
			return
		}
		if v.MissingResult {
			ledgerReply(rw, id, message{"content": []message{}}, v)
			return
		}
		if v.WrongMutationID {
			id = json.RawMessage("99")
		}
		if v.MutationAmount != 0 {
			out["amount"] = v.MutationAmount
		}
		if v.ReflectSecret {
			out["name"] = args["access_code"]
		}
		if v.ReflectBearer {
			out["name"] = w.Token(subject)
		}
	}
	if v.ForeignProject {
		if rows, ok := out["items"].([]message); ok && len(rows) > 0 {
			rows[len(rows)-1]["project_id"] = otherProject(project)
		} else {
			out["project_id"] = otherProject(project)
		}
	}
	data, _ := json.Marshal(out)
	ledgerReply(rw, id, toolResult(data), v)
}

func ledgerReply(rw http.ResponseWriter, id json.RawMessage, result message, v Variant) {
	if v.ProviderText != "" {
		result["content"] = []message{{"type": "text", "text": v.ProviderText}}
	}
	reply(rw, id, result, v)
}

// Entry returns a snapshot of the stored object, independent of any response fault.
func (w *World) Entry(project, id string) map[string]any {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.entries[project][id])
}

func ledgerAbsent(rw http.ResponseWriter, id json.RawMessage, v Variant) {
	ledgerReply(rw, id, message{"isError": true, "content": []message{}, "_meta": message{"cloud.ru/objectStatus": "not_found_or_hidden"}}, v)
}

// Check the subject and apply a change in one critical section. No
// credential, settings or secret argument is ever saved in the world.
func (w *World) applyLedger(subject, project, name string, args message, deferDelete bool) message {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tokens[subject] == "" || !evaluate(subject, C, project) {
		return nil
	}
	rows := w.entries[project]
	id, _ := args["id"].(string)
	row := rows[id]
	if name == "entry.list" {
		limit := 50
		if v, ok := args["limit"].(json.Number); ok {
			limit, _ = strconv.Atoi(v.String())
		}
		if limit < 1 || limit > 100 {
			return nil
		}
		token, _ := args["page_token"].(string)
		items := []message{}
		out := message{"project_id": project}
		for _, key := range slices.Sorted(maps.Keys(rows)) {
			item := rows[key]
			if key <= token || args["state"] == "open" && item["active"] != true || args["state"] == "closed" && item["active"] != false {
				continue
			}
			if len(items) == limit {
				out["next_page_token"] = items[limit-1]["id"]
				break
			}
			items = append(items, maps.Clone(item))
		}
		out["items"] = items
		return out
	}
	if name != "entry.create" && row == nil {
		return nil
	}
	switch name {
	case "entry.get":
		return maps.Clone(row)
	case "entry.create":
		w.serial++
		id = "e-" + strconv.Itoa(w.serial)
		row = message{"project_id": project, "id": id, "name": args["name"], "amount": 0, "active": true}
		rows[id] = row
	case "entry.update":
		for _, k := range []string{"amount", "active", "name"} {
			if v, ok := args[k]; ok {
				row[k] = v
			}
		}
	case "entry.run":
		w.serial++
		row = message{"project_id": project, "id": "r-" + strconv.Itoa(w.serial)}
	case "entry.delete":
		if !deferDelete {
			delete(rows, id)
		}
		// A 204 from the storage service becomes an empty MCP projection.
		row = message{"project_id": project}
	default:
		return nil
	}
	w.counts.Writes++
	return maps.Clone(row)
}
