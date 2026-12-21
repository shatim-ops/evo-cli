// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCanonicalEndpoint(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"", "https://s3.cloud.ru"},
		{"https://S3.Cloud.RU:443/", "https://s3.cloud.ru"},
		{"s3.cloud.ru/", "https://s3.cloud.ru"},
		{"http://127.0.0.1:80/", "http://127.0.0.1"},
		{"http://127.0.0.1:9000/custom/", "http://127.0.0.1:9000/custom"},
		{"https://user:pass@S3.Example.COM:8443/p/?q=1#frag", "https://s3.example.com:8443/p"},
		{"ftp://s3.example.com", ""},
	} {
		if got := CanonicalEndpoint(tc.in); got != tc.want {
			t.Errorf("CanonicalEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPutAndRemoveObjectMeta_VersionedDeleteMarker(t *testing.T) {
	var deleteMarker bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			w.Header().Set("ETag", `"abc"`)
			w.Header().Set("X-Amz-Version-Id", "ver-1")
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			if deleteMarker {
				w.Header().Set("X-Amz-Delete-Marker", "true")
				w.Header().Set("X-Amz-Version-Id", "dm-1")
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, err := New(Config{Endpoint: srv.URL, AccessKey: "ak", SecretKey: "fixture-s3-versioning-secret", Region: "ru-central-1"})
	if err != nil {
		t.Fatal(err)
	}

	putRes, err := cli.PutObjectMeta(context.Background(), "bkt", "obj.txt", []byte("hello"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if putRes.Size != 5 || putRes.VersionID != "ver-1" {
		t.Fatalf("PutObjectMeta = %+v, want Size=5 VersionID=ver-1", putRes)
	}

	deleteMarker = true
	rmRes, err := cli.RemoveObjectMeta(context.Background(), "bkt", "obj.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !rmRes.DeleteMarker || rmRes.VersionID != "dm-1" {
		t.Fatalf("RemoveObjectMeta(delete marker) = %+v, want DeleteMarker=true VersionID=dm-1", rmRes)
	}

	deleteMarker = false
	rmRes, err = cli.RemoveObjectMeta(context.Background(), "bkt", "obj.txt")
	if err != nil {
		t.Fatal(err)
	}
	if rmRes.DeleteMarker {
		t.Fatalf("RemoveObjectMeta(permanent) = %+v, want DeleteMarker=false", rmRes)
	}
}
