// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// GetObject с пределом: объект больше предела — TooLargeError с размером,
// а не чтение целиком (объект Object Storage бывает до 5 ТБ).
func TestGetObject_Limit(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Last-Modified", "Mon, 12 Oct 2026 10:00:00 GMT")
		w.Header().Set("ETag", `"e"`)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := c.GetObject(context.Background(), "bucket", "k", 4096); err != nil || len(data) != len(body) {
		t.Fatalf("under the limit: %d bytes, %v", len(data), err)
	}
	_, err = c.GetObject(context.Background(), "bucket", "k", 1024)
	var tl *TooLargeError
	if !errors.As(err, &tl) || tl.Limit != 1024 || tl.Size != int64(len(body)) {
		t.Fatalf("over the limit: %#v", err)
	}
}

func TestListBuckets_ShapesAndErrors(t *testing.T) {
	const emptyXML = `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets></ListAllMyBucketsResult>`
	const oneBucketXML = `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets><Bucket><Name>alpha</Name><CreationDate>2026-10-12T10:00:00Z</CreationDate></Bucket></Buckets></ListAllMyBucketsResult>`
	const unnamedBucketXML = `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets><Bucket><Name></Name><CreationDate>2026-10-12T10:00:00Z</CreationDate></Bucket></Buckets></ListAllMyBucketsResult>`

	for _, tc := range []struct {
		name   string
		status int
		body   string
		header string
		want   int // -1 means error
	}{
		{"empty list", http.StatusOK, emptyXML, "", 0},
		{"one bucket", http.StatusOK, oneBucketXML, "", 1},
		{"unnamed bucket", http.StatusOK, unnamedBucketXML, "", -1},
		{"null body", http.StatusOK, `null`, "", -1},
		{"truncated xml", http.StatusOK, `<ListAllMyBucketsResult><Buckets><Bucket>`, "", -1},
		{"partial status 206", http.StatusPartialContent, emptyXML, "", -1},
		{"unexpected content range", http.StatusOK, emptyXML, "bytes 0-10/20", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" {
					w.Header().Set("Content-Range", tc.header)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.ListBuckets(context.Background())
			if tc.want < 0 {
				if err == nil || got != nil {
					t.Fatalf("got=%v err=%v, want nil and error", got, err)
				}
				return
			}
			if err != nil || len(got) != tc.want {
				t.Fatalf("got=%v err=%v, want %d", got, err, tc.want)
			}
		})
	}
}

func TestListObjects_PaginationAndErrors(t *testing.T) {
	const page1 = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>true</IsTruncated><NextContinuationToken>p2</NextContinuationToken><Contents><Key>a.txt</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`
	const page2 = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>false</IsTruncated><Contents><Key>b.txt</Key><Size>2</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents></ListBucketResult>`
	const empty = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`
	const emptyKey = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>false</IsTruncated><Contents><Key></Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`

	for _, tc := range []struct {
		name  string
		pages []string
		stat2 int
		want  int // -1 means error
	}{
		{"empty", []string{empty}, http.StatusOK, 0},
		{"valid two pages", []string{page1, page2}, http.StatusOK, 2},
		{"empty key", []string{emptyKey}, http.StatusOK, -1},
		{"null body", []string{`null`}, http.StatusOK, -1},
		{"broken second page 206", []string{page1, page2}, http.StatusPartialContent, -1},
		{"broken second page malformed xml", []string{page1, `<ListBucketResult><Contents>`}, http.StatusOK, -1},
		{"broken second page 404", []string{page1, `<Error><Code>NoSuchBucket</Code><Message>gone</Message></Error>`}, http.StatusNotFound, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads++
				if reads == 2 {
					if tok := r.URL.Query().Get("continuation-token"); tok != "p2" {
						t.Errorf("second page continuation-token = %q, want p2", tok)
					}
					w.WriteHeader(tc.stat2)
				}
				idx := min(reads-1, len(tc.pages)-1)
				_, _ = w.Write([]byte(tc.pages[idx]))
			}))
			defer srv.Close()

			c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.ListObjects(context.Background(), "demo-bucket", "", 100)
			if tc.want < 0 {
				if err == nil || got != nil {
					t.Fatalf("got=%v err=%v, want nil and error", got, err)
				}
				return
			}
			if err != nil || len(got) != tc.want {
				t.Fatalf("got=%v err=%v, want %d", got, err, tc.want)
			}
			if tc.want == 2 && got[1].Key != "b.txt" {
				t.Errorf("second object = %+v, want b.txt", got[1])
			}
		})
	}
}
