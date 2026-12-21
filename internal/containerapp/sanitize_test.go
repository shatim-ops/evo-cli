// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package containerapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestOperationHTTP200Error_MasksReflectedSecrets(t *testing.T) {
	// Overflow in a child so later tests never inherit the full secret tables.
	const child = "EVO_TEST_SECRET_CHILD"
	if os.Getenv(child) != t.Name() {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
		cmd.Env = append(os.Environ(), child+"="+t.Name())
		if testing.Verbose() {
			cmd.Args = append(cmd.Args, "-test.v")
		}
		output, err := cmd.CombinedOutput()
		out := string(output)
		if err != nil || strings.Contains(out, "no tests to run") || !strings.Contains(out, "PASS") {
			t.Fatalf("isolated %s failed (%v):\n%s", t.Name(), err, out)
		}
		if testing.Verbose() {
			t.Log(out)
		}
		return
	}

	const (
		bearerTok = "CA-SYNTH-BEARER-2909-TOKEN-9911"
		envSecret = "CA-SYNTH-SECRET-2909-VALUE-8822"
		opUUID    = "00000009-aaaa-4bbb-8ccc-123456789012"
	)
	t.Setenv("CLOUDRU_SECRET", envSecret)

	// Evict global FIFO to prove c.token is still masked via extraSecrets.
	for i := range 1100 {
		clierrors.RegisterProcessSecret(fmt.Sprintf("ca-fifo-evict-tok-%05d", i))
	}

	t.Run("create_delete_startstop_mask_message_code_and_id", func(t *testing.T) {
		bodies := map[string]string{
			"POST /v2/containers": fmt.Sprintf(
				`{"id":%q,"error":{"code":13,"message":"qa-failure Authorization: Bearer %s secret %s"}}`,
				opUUID, bearerTok, envSecret,
			),
			"DELETE /v2/containers/qa-demo": fmt.Sprintf(
				`{"id":"op-Bearer %s","error":{"code":"ERR_%s","message":"delete failed %s"}}`,
				bearerTok, envSecret, bearerTok,
			),
			"POST /v2/containers/qa-demo:start": fmt.Sprintf(
				`{"id":%q,"error":{"code":13,"message":"start failed Authorization: Bearer %s %s"}}`,
				envSecret, bearerTok, envSecret,
			),
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Method + " " + r.URL.Path
			body, ok := bodies[key]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		cli := New(bearerTok, "proj-1", srv.URL)
		ctx := httpretry.WithActiveSecrets(context.Background(), envSecret)

		opCreate, err := cli.Create(ctx, CreateContainerReq{
			Name: "qa-demo",
			Template: Template{
				Containers: []Container{{Name: "qa-demo", Image: "nginx:1.27"}},
			},
		})
		if err != nil {
			t.Fatalf("Create returned error: %v", err)
		}
		rawCreate, _ := json.Marshal(opCreate)
		if strings.Contains(string(rawCreate), bearerTok) || strings.Contains(string(rawCreate), envSecret) {
			t.Fatalf("Create leaked secret: %s", rawCreate)
		}
		if !strings.Contains(string(rawCreate), "[REDACTED]") {
			t.Fatalf("Create missing [REDACTED]: %s", rawCreate)
		}
		if opCreate.ID != opUUID {
			t.Fatalf("Create op.ID = %q, want %q", opCreate.ID, opUUID)
		}
		errMap, ok := opCreate.Error.(map[string]any)
		if !ok || errMap["code"] != float64(13) {
			t.Fatalf("Create op.Error = %#v, want code=13", opCreate.Error)
		}

		opDel, err := cli.Delete(ctx, "qa-demo")
		if err != nil {
			t.Fatalf("Delete returned error: %v", err)
		}
		rawDel, _ := json.Marshal(opDel)
		if strings.Contains(string(rawDel), bearerTok) || strings.Contains(string(rawDel), envSecret) {
			t.Fatalf("Delete leaked secret: %s", rawDel)
		}
		if !strings.Contains(string(rawDel), "[REDACTED]") {
			t.Fatalf("Delete missing [REDACTED]: %s", rawDel)
		}

		opStart, err := cli.StartStop(ctx, "qa-demo", "start")
		if err != nil {
			t.Fatalf("StartStop returned error: %v", err)
		}
		rawStart, _ := json.Marshal(opStart)
		if strings.Contains(string(rawStart), bearerTok) || strings.Contains(string(rawStart), envSecret) {
			t.Fatalf("StartStop leaked secret: %s", rawStart)
		}
		if opStart.ID != "[REDACTED]" {
			t.Fatalf("StartStop op.ID = %q, want [REDACTED]", opStart.ID)
		}
	})

	t.Run("ambiguous_json_fails_closed", func(t *testing.T) {
		oldLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(oldLang) })
		i18n.SetLang(i18n.EN)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":"%s","error":{"message":"safe","message":"leak %s %s"}}`, envSecret, bearerTok, envSecret)
		}))
		defer srv.Close()

		op, err := New(bearerTok, "proj-1", srv.URL).Create(context.Background(), CreateContainerReq{
			Name: "qa-demo",
			Template: Template{
				Containers: []Container{{Name: "qa-demo", Image: "nginx:1.27"}},
			},
		})
		if err != nil {
			t.Fatalf("Create returned error: %v", err)
		}
		raw, _ := json.Marshal(op)
		if strings.Contains(string(raw), bearerTok) || strings.Contains(string(raw), envSecret) {
			t.Fatalf("ambiguous JSON leaked secret: %s", raw)
		}
		if op.ID != "" {
			t.Fatalf("ambiguous JSON kept op.ID = %q, want empty", op.ID)
		}
		errMap, ok := op.Error.(map[string]any)
		if !ok || !clierrors.IsOmittedBody(fmt.Sprint(errMap["message"])) {
			t.Fatalf("ambiguous JSON op.Error = %#v, want omitted body placeholder", op.Error)
		}
	})

	t.Run("control_http_403_and_500_still_masked", func(t *testing.T) {
		for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = fmt.Fprintf(w, `{"message":"denied Authorization: Bearer %s secret %s"}`, bearerTok, envSecret)
			}))
			_, err := New(bearerTok, "proj-1", srv.URL).Create(context.Background(), CreateContainerReq{
				Name: "qa-demo",
				Template: Template{
					Containers: []Container{{Name: "qa-demo", Image: "nginx:1.27"}},
				},
			})
			srv.Close()
			if err == nil {
				t.Fatalf("HTTP %d: expected error", status)
			}
			if strings.Contains(err.Error(), bearerTok) || strings.Contains(err.Error(), envSecret) {
				t.Fatalf("HTTP %d leaked secret: %v", status, err)
			}
			if !strings.Contains(err.Error(), "[REDACTED]") {
				t.Fatalf("HTTP %d missing [REDACTED]: %v", status, err)
			}
		}
	})

	t.Run("short_active_secret_redacts_message_but_keeps_safe_uuid_and_code", func(t *testing.T) {
		oldLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(oldLang) })
		i18n.SetLang(i18n.EN)

		const shortTok = "tok"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":%q,"error":{"code":13,"message":"rejected token=synth-val-123"}}`, opUUID)
		}))
		defer srv.Close()

		ctx := httpretry.WithActiveSecrets(context.Background(), shortTok)
		op, err := New(bearerTok, "proj-1", srv.URL).Create(ctx, CreateContainerReq{
			Name: "qa-demo",
			Template: Template{
				Containers: []Container{{Name: "qa-demo", Image: "nginx:1.27"}},
			},
		})
		if err != nil {
			t.Fatalf("Create returned error: %v", err)
		}
		if op.ID != opUUID {
			t.Fatalf("op.ID = %q, want %q", op.ID, opUUID)
		}
		errMap, ok := op.Error.(map[string]any)
		if !ok {
			t.Fatalf("op.Error = %#v, want map", op.Error)
		}
		if errMap["code"] != float64(13) {
			t.Fatalf("op.Error.code = %#v, want 13", errMap["code"])
		}
		if !clierrors.IsBodyRedacted(fmt.Sprint(errMap["message"])) {
			t.Fatalf("op.Error.message = %#v, want body-redacted placeholder", errMap["message"])
		}
		if strings.Contains(fmt.Sprint(errMap["message"]), "synth-val-123") {
			t.Fatalf("op.Error.message leaked value: %#v", errMap["message"])
		}
	})
}
