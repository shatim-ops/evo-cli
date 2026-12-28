// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

// Keep the profile-derived key and the canonical scope out of the token.
// One byte of limit and a 16-byte tag leave 367 bytes for a provider cursor.
type adapterPage struct {
	spec          adapterPagination
	key           [16]byte
	scope         []byte
	limit, offset int
	cursor        string
}

const pageTagSize = 16

func (p *adapterPage) tag(payload []byte) []byte {
	mac := hmac.New(sha256.New, p.key[:])
	mac.Write(p.scope)
	mac.Write(payload)
	return mac.Sum(nil)[:pageTagSize]
}

func (p *adapterPage) init(mod Module, op Operation, spec adapterPagination, args map[string]any, key [16]byte) error {
	if key == ([16]byte{}) {
		return errToken
	}
	p.key = key
	p.spec = spec
	filters := map[string]any{}
	for _, arg := range op.Args {
		if v, ok := args[arg.Name]; ok {
			filters[arg.Name] = v
		}
	}
	p.scope, _ = json.Marshal([]any{"v1", mod.Module, mod.Version, mod.ManifestSHA256, op.Name, spec.Mode, strings.ToLower(args["project_id"].(string)), filters})
	limit, explicit := integer(args["limit"])
	if !explicit {
		limit = 50
	}
	p.limit = limit
	token, ok := args["page_token"].(string)
	if !ok {
		return nil
	}
	invalid := clerrors.New(clerrors.CodeUsage, i18n.T("Invalid page_token for this request", "Для этого запроса page_token недействителен"), "")
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) <= 1+pageTagSize {
		return invalid
	}
	payload, tag := raw[:len(raw)-pageTagSize], raw[len(raw)-pageTagSize:]
	if !hmac.Equal(tag, p.tag(payload)) {
		return invalid
	}
	p.limit = int(payload[0])
	if p.limit < 1 || p.limit > 100 || explicit && p.limit != limit {
		return invalid
	}
	data := payload[1:]
	if spec.Mode == "offset" {
		if len(data) != 4 {
			return invalid
		}
		p.offset = int(binary.BigEndian.Uint32(data))
		if p.offset <= 0 || p.offset > 100000 {
			return invalid
		}
	} else {
		p.cursor = string(data)
		if !safeText(p.cursor) {
			return invalid
		}
	}
	return nil
}

func (p *adapterPage) query(q url.Values) {
	q.Set(p.spec.Limit, strconv.Itoa(min(p.limit, 50)))
	if p.spec.Mode == "offset" {
		q.Set(p.spec.Offset, strconv.Itoa(p.offset))
	} else if p.cursor != "" {
		q.Set(p.spec.Cursor, p.cursor)
	}
}

func (p *adapterPage) next(doc map[string]any, count int) (string, error) {
	if count > min(p.limit, 50) {
		return "", errObject
	}
	payload := []byte{byte(p.limit)}
	if p.spec.Mode == "offset" {
		value, _ := selectField(doc, p.spec.Total)
		total, ok := integer(value)
		offset := p.offset + count
		if !ok || total < offset {
			return "", errObject
		}
		if total == offset {
			return "", nil
		}
		if count == 0 || offset > 100000 {
			return "", errObject
		}
		payload = binary.BigEndian.AppendUint32(payload, uint32(offset))
	} else {
		value, exists := selectField(doc, p.spec.Next)
		if !exists || value == "" {
			return "", nil
		}
		cursor, ok := value.(string)
		if !ok || !safeText(cursor) || cursor == p.cursor || len(cursor) > 367 || secretsent.HasURLUserinfo(cursor) {
			return "", errObject
		}
		payload = append(payload, cursor...)
	}
	token := base64.RawURLEncoding.EncodeToString(append(payload, p.tag(payload)...))
	if !pageToken.MatchString(token) {
		return "", errObject
	}
	return token, nil
}
