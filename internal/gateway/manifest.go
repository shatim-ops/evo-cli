// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

const (
	legacyContract     = "1.0"
	currentContract    = "1.1"
	maxLegacyTools     = 16
	maxTools           = 32
	maxFields          = 32
	maxEnum            = 64
	maxNoteRunes       = 160
	maxNoteBytes       = 320
	fieldNoteSeparator = " — "
	// MaxOperationTextBytes leaves 600 bytes of each MCP tools/list entry
	// for the name, schema, annotations, delimiters and fixed warnings.
	MaxOperationTextBytes = 900
	maxIDRunes            = 256
	maxIDBytes            = 512
	maxFieldRunes         = 1024
	maxFieldBytes         = 2048
)

var (
	tokenRef     = regexp.MustCompile(`^EVO_MODULE_[A-Z][A-Z0-9]{1,15}_TOKEN$`)
	moduleName   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	prefix       = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}_$`)
	verb         = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z][a-z0-9]*)*$`)
	fieldName    = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z][a-z0-9]*)*$`)
	upstreamName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	errManifest  = i18n.Err("invalid module metadata", "некорректные данные модуля")
	errAuth      = i18n.Err("invalid module token reference", "недопустимая ссылка на токен модуля")
	errEndpoint  = i18n.Err("invalid module endpoint", "недопустимый адрес модуля")
	errOperation = i18n.Err("invalid module operation", "некорректная операция модуля")
	errField     = i18n.Err("invalid module field", "некорректное поле модуля")
	errCollision = i18n.Err("gateway name collision", "совпадение имён в шлюзе")
)

type Text struct {
	RU string `json:"ru"`
	EN string `json:"en"`
}

func (s Text) valid(chars, octets int) bool {
	return bounded(s.RU, chars, octets) && bounded(s.EN, chars, octets)
}

type Manifest struct {
	Contract  string      `json:"contract"`
	Module    string      `json:"module"`
	Version   string      `json:"version"`
	Owner     string      `json:"owner"`
	OnCall    string      `json:"on_call"`
	Prefix    string      `json:"prefix"`
	Group     string      `json:"group"`
	GroupHelp Text        `json:"group_help"`
	Endpoint  string      `json:"endpoint"`
	Auth      string      `json:"auth"`
	Tools     []Operation `json:"tools"`
}

type Operation struct {
	Name         string `json:"name"`
	Profile      string `json:"profile"`
	ObjectKind   string `json:"object_kind"`
	UpstreamName string `json:"upstream_name"`
	CLI          struct {
		Verb string `json:"verb"`
	} `json:"cli"`
	Title        string      `json:"title,omitempty"`
	Description  Text        `json:"description"`
	ProjectProof string      `json:"project_proof,omitempty"`
	Args         []Argument  `json:"args,omitempty"`
	AtMostOne    [][]string  `json:"at_most_one,omitempty"`
	Item         *ObjectSpec `json:"item,omitempty"`
	Mutation     *Mutation   `json:"mutation,omitempty"`
	Result       *ObjectSpec `json:"result,omitempty"`
	ID           Identifier  `json:"id,omitzero"`
	Fields       []Field     `json:"fields,omitempty"`
}

type Identifier struct {
	RU        string `json:"ru"`
	EN        string `json:"en"`
	Format    string `json:"format,omitempty"`
	MinLength int    `json:"minLength"`
	MaxLength int    `json:"maxLength"`
}

type Field struct {
	Type      string   `json:"type,omitempty"`
	Name      string   `json:"name"`
	RU        string   `json:"ru"`
	EN        string   `json:"en"`
	MaxLength int      `json:"maxLength,omitempty"`
	Enum      []string `json:"enum,omitempty"`
	Optional  bool     `json:"optional,omitempty"`
	Note      *Text    `json:"note,omitempty"`
}

func (m Manifest) validate() error {
	return m.validateFor("EVO_MODULE_" + strings.ToUpper(m.Group) + "_TOKEN")
}

func (m Manifest) validateEmbedded() error {
	if !IsEmbedded(m.Group) || m.Group != m.Module || m.Contract != currentContract || !isPlatformHost(m.Endpoint) {
		return errBinding
	}
	return m.validateFor("profile")
}

func (m Manifest) validateFor(auth string) error {
	if (m.Contract != legacyContract && m.Contract != currentContract) || m.Contract == legacyContract && len(m.Tools) > maxLegacyTools || !moduleName.MatchString(m.Module) || !validVersion(m.Version) ||
		!bounded(m.Owner, 128, 256) || !bounded(m.OnCall, 128, 256) || !prefix.MatchString(m.Prefix) || m.Prefix != m.Group+"_" ||
		!m.GroupHelp.valid(256, 512) || len(m.Tools) == 0 || len(m.Tools) > maxTools {
		return errManifest
	}
	if m.Auth != auth {
		return errAuth
	}
	if !validEndpoint(m.Endpoint) {
		return errEndpoint
	}
	names, upstream := map[string]bool{}, map[string]bool{}
	for _, op := range m.Tools {
		if (m.Contract == legacyContract && op.Profile != "object-get/1") || !fieldName.MatchString(op.ObjectKind) || len(op.ObjectKind) > 64 ||
			!upstreamName.MatchString(op.UpstreamName) || !verb.MatchString(op.CLI.Verb) || op.CLI.Verb == "help" ||
			op.Name != m.Prefix+strings.ReplaceAll(op.CLI.Verb, "-", "_") || len(op.Name) > 64 ||
			op.Title != "" && !bounded(op.Title, 128, 256) || !op.Description.valid(512, 1024) {
			return errOperation
		}
		if names[op.Name] || upstream[op.UpstreamName] {
			return errCollision
		}
		names[op.Name], upstream[op.UpstreamName] = true, true
		if m.Contract == currentContract {
			continue
		}
		if op.ProjectProof != "" || op.Args != nil || op.AtMostOne != nil || op.Item != nil || op.Mutation != nil || op.Result != nil {
			return errJSON
		}
		for _, f := range op.Fields {
			if f.Type != "" {
				return errJSON
			}
		}
		if err := op.validateFields(); err != nil {
			return err
		}
	}
	if m.Contract == currentContract {
		return m.validateProfiles()
	}
	return nil
}

// Field declarations may not shadow identity, consent or response keys.
var reservedFields = map[string]bool{
	"id": true, "project_id": true, "module_answer": true, "_untrusted": true,
	"error": true, "pending_operations": true, "config_changed": true,
	"confirmed": true, "approval": true, "confirmation_required": true,
	"retry_confirmation": true, "preview": true, "preview_id": true,
	"next_tool": true, "next_args": true, "hint": true, "reason": true,
	"interrupted": true, "untrusted": true, "redacted": true,
}

func reservedField(name string) bool {
	return reservedFields[name] || secretsent.HasRoot(name)
}

// Count the bytes as sent in tools/list, including JSON escapes. The
// enclosing quotes are part of the fixed overhead.
func textBytes(s string) int {
	b, _ := json.Marshal(s)
	return len(b) - 2
}

func (op Operation) validateFields() error {
	id := op.ID
	if !(Text{id.RU, id.EN}).valid(128, 256) || id.MinLength < 1 || id.MaxLength < id.MinLength || id.MaxLength > maxIDRunes ||
		id.Format != "" && (id.Format != "uuid" || id.MinLength != 36 || id.MaxLength != 36) ||
		len(op.Fields) == 0 || len(op.Fields) > maxFields {
		return errField
	}
	title := textBytes(op.Title)
	en := title + textBytes(id.EN) + textBytes(op.Description.EN)
	ru := title + textBytes(id.RU) + textBytes(op.Description.RU)
	fields := map[string]bool{}
	for _, f := range op.Fields {
		if !fieldName.MatchString(f.Name) || len(f.Name) > 64 || reservedField(f.Name) || fields[f.Name] ||
			!(Text{f.RU, f.EN}).valid(128, 256) || f.MaxLength < 1 || f.MaxLength > maxFieldRunes ||
			f.Note != nil && !f.Note.valid(maxNoteRunes, maxNoteBytes) || f.Enum != nil && (len(f.Enum) == 0 || len(f.Enum) > maxEnum) {
			return errField
		}
		fields[f.Name] = true
		if f.Note != nil {
			// strings.Join in ExternalRead.tool adds a space per note.
			prefixBytes := 1 + len(f.Name) + len(fieldNoteSeparator)
			en += prefixBytes + textBytes(f.Note.EN)
			ru += prefixBytes + textBytes(f.Note.RU)
		}
		seen := map[string]bool{}
		for _, v := range f.Enum {
			if !bounded(v, f.MaxLength, maxFieldBytes) || seen[v] {
				return errField
			}
			seen[v] = true
		}
	}
	if en > MaxOperationTextBytes || ru > MaxOperationTextBytes {
		return errOperation
	}
	return nil
}
