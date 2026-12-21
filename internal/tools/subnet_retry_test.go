// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestSubnetDeleteLostResponse(t *testing.T) {
	stackHome(t)
	world := newSubnetAPI()
	state := "created"
	writes := 0
	tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == "DELETE" {
			writes++
			return nil, io.EOF
		}
		if r.URL.Path == "/api/v1/subnets/"+subnetOld && state == "unknown" {
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusInternalServerError)
			return rec.Result(), nil
		}
		if r.URL.Path == "/api/v1/subnets/"+subnetOld && state == "deleting" {
			rec := httptest.NewRecorder()
			fmt.Fprintf(rec, `{"id":%q,"name":"old","state":"deleting"}`, subnetOld)
			return rec.Result(), nil
		}
		return world.RoundTrip(r)
	})
	dir := t.TempDir()
	newRegistry := func() *Registry {
		cloud := provision.NewCloudRuAdapter(&http.Client{Transport: tr}, "")
		cloud.Backoff = time.Millisecond
		r := raRegistry(t, tr, cloud, nil)
		r.SetStateDir(dir)
		return r
	}
	args := map[string]any{"subnet_id": subnetOld, "confirmed": true}
	m, text, failed := callNamed(t, newRegistry(), "subnet_delete", args)
	pending := func() int { return len(intent.Pending(intent.Dir(dir))) }
	if !failed || m["status"] == "already_deleted" || writes != 1 || pending() != 1 {
		t.Errorf("lost answer: writes=%d pending=%d: %s", writes, pending(), text)
	}
	state = "unknown"
	m, text, failed = callNamed(t, newRegistry(), "subnet_delete", args)
	if !failed || m["status"] == "already_deleted" || writes != 1 || pending() != 1 {
		t.Errorf("unavailable card: writes=%d pending=%d: %s", writes, pending(), text)
	}
	state = "deleting"
	m, text, failed = callNamed(t, newRegistry(), "subnet_delete", args)
	prev, _ := m["previous_delete"].(map[string]any)
	if failed || m["status"] != "deleting" || prev["sent"] != true || prev["settled"] != true || writes != 1 || pending() != 0 {
		t.Errorf("in progress: writes=%d pending=%d: %s", writes, pending(), text)
	}
	state = "gone"
	world.gone = true
	m, text, failed = callNamed(t, newRegistry(), "subnet_delete", args)
	if failed || m["status"] != "already_deleted" || writes != 1 || pending() != 0 {
		t.Errorf("gone: writes=%d pending=%d: %s", writes, pending(), text)
	}
}

func TestSubnetDeleteExplicitRefusal(t *testing.T) {
	for _, status := range []int{401, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			prev := httpretry.OnTokenRenewed(func(_ context.Context, tok string) (string, bool) { return "renewed-token", tok != "renewed-token" })
			t.Cleanup(func() { httpretry.OnTokenRenewed(prev) })
			world := newSubnetAPI()
			writes := 0
			tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == "DELETE" {
					writes++
					if writes == 1 {
						rec := httptest.NewRecorder()
						rec.WriteHeader(status)
						return rec.Result(), nil
					}
					if status == 401 && r.Header.Get("Authorization") != "Bearer renewed-token" {
						t.Error("original token reused")
					}
				}
				return world.RoundTrip(r)
			})
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: tr}, "")
			cloud.Backoff = time.Millisecond
			m, text, failed := callNamed(t, raRegistry(t, tr, cloud, nil), "subnet_delete", map[string]any{"subnet_id": subnetOld, "confirmed": true})
			if failed || m["status"] != "deleted" || writes != 2 {
				t.Fatalf("writes=%d: %s", writes, text)
			}
		})
	}
}
