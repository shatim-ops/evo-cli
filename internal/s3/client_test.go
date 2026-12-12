// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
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
		{"empty continuation token", http.StatusOK, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets><ContinuationToken></ContinuationToken></ListAllMyBucketsResult>`, "", 0},
		{"explicit IsTruncated false", http.StatusOK, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets><IsTruncated>false</IsTruncated></ListAllMyBucketsResult>`, "", 0},
		{"non-empty continuation token", http.StatusOK, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets><ContinuationToken>next-page</ContinuationToken></ListAllMyBucketsResult>`, "", -1},
		{"explicit IsTruncated true", http.StatusOK, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets><IsTruncated>true</IsTruncated></ListAllMyBucketsResult>`, "", -1},
		{"broken tail after closing root", http.StatusOK, emptyXML + `<broken`, "", -1},
		{"extra element after closing root", http.StatusOK, emptyXML + `<Extra/>`, "", -1},
		{"unnamed bucket", http.StatusOK, unnamedBucketXML, "", -1},
		{"other XML root", http.StatusOK, `<OtherResult/>`, "", -1},
		{"list objects XML root", http.StatusOK, `<ListBucketResult><Name>a</Name><IsTruncated>false</IsTruncated></ListBucketResult>`, "", -1},
		{"missing Buckets element", http.StatusOK, `<ListAllMyBucketsResult/>`, "", -1},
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
				if err == nil || got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("got=%v err=%v (reason=%s), want nil and API_ERROR", got, err, clierrors.Reason(err))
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
	const page2Dup = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>false</IsTruncated><Contents><Key>a.txt</Key><Size>2</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents></ListBucketResult>`
	const page2SameTok = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>true</IsTruncated><NextContinuationToken>p2</NextContinuationToken><Contents><Key>b.txt</Key><Size>2</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents></ListBucketResult>`
	const page2NoTok = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>true</IsTruncated><Contents><Key>b.txt</Key><Size>2</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents></ListBucketResult>`
	const empty = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`
	const emptyKey = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>false</IsTruncated><Contents><Key></Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`
	const emptyKeyThenMore = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>false</IsTruncated>` +
		`<Contents><Key></Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents>` +
		`<Contents><Key>a.txt</Key><Size>2</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents>` +
		`<Contents><Key>b.txt</Key><Size>3</Size><LastModified>2026-10-12T10:00:02Z</LastModified></Contents>` +
		`<Contents><Key>c.txt</Key><Size>4</Size><LastModified>2026-10-12T10:00:03Z</LastModified></Contents></ListBucketResult>`
	const threeObjects = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>false</IsTruncated>` +
		`<Contents><Key>a.txt</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents>` +
		`<Contents><Key>b.txt</Key><Size>2</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents>` +
		`<Contents><Key>c.txt</Key><Size>3</Size><LastModified>2026-10-12T10:00:02Z</LastModified></Contents></ListBucketResult>`

	for _, tc := range []struct {
		name     string
		pages    []string
		stat1    int
		stat2    int
		maxKeys  int
		want     int // -1 means error
		wantCode string
	}{
		{"empty", []string{empty}, http.StatusOK, http.StatusOK, 100, 0, ""},
		{"empty without optional Name and KeyCount", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated></ListBucketResult>`}, http.StatusOK, http.StatusOK, 100, 0, ""},
		{"empty with matching KeyCount 0", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><KeyCount>0</KeyCount><IsTruncated>false</IsTruncated></ListBucketResult>`}, http.StatusOK, http.StatusOK, 100, 0, ""},
		{"matching KeyCount with Contents and CommonPrefixes", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><KeyCount>2</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>a.txt</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents><CommonPrefixes><Prefix>sub/</Prefix></CommonPrefixes></ListBucketResult>`}, http.StatusOK, http.StatusOK, 100, 2, ""},
		{"wrong bucket Name", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>other-bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"empty bucket Name element", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name></Name><IsTruncated>false</IsTruncated></ListBucketResult>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"KeyCount 1 with 0 objects", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><KeyCount>1</KeyCount><IsTruncated>false</IsTruncated></ListBucketResult>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"KeyCount 0 with 1 object", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><KeyCount>0</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>a.txt</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"broken tail after closing root", []string{empty + `<broken`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"extra element after closing root", []string{empty + `<Extra/>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"valid two pages", []string{page1, page2}, http.StatusOK, http.StatusOK, 100, 2, ""},
		{"early stop by maxKeys", []string{threeObjects}, http.StatusOK, http.StatusOK, 1, 1, ""},
		{"duplicate key on first page with maxKeys 1", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><KeyCount>2</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>dup</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents><Contents><Key>dup</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`}, http.StatusOK, http.StatusOK, 1, -1, clierrors.CodeAPIError},
		{"duplicate key on first page with maxKeys 100", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><KeyCount>2</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>dup</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents><Contents><Key>dup</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"empty key after normal object with maxKeys 1", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><KeyCount>2</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>a.txt</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents><Contents><Key></Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`}, http.StatusOK, http.StatusOK, 1, -1, clierrors.CodeAPIError},
		{"missing key element in Contents", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><KeyCount>1</KeyCount><IsTruncated>false</IsTruncated><Contents><Size>1</Size></Contents></ListBucketResult>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"multiple key elements in Contents", []string{`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><KeyCount>1</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>a.txt</Key><Key>b.txt</Key><Size>1</Size></Contents></ListBucketResult>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"empty key", []string{emptyKey}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"empty key before normal objects", []string{emptyKeyThenMore}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"other XML root", []string{`<OtherResult/>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"list buckets XML root", []string{`<ListAllMyBucketsResult><Buckets/></ListAllMyBucketsResult>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"missing required elements", []string{`<ListBucketResult/>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"null body", []string{`null`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"duplicate key on second page", []string{page1, page2Dup}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"repeated continuation token", []string{page1, page2SameTok}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"truncated without continuation token", []string{page1, page2NoTok}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"broken second page 206", []string{page1, page2}, http.StatusOK, http.StatusPartialContent, 100, -1, clierrors.CodeAPIError},
		{"broken second page malformed xml", []string{page1, `<ListBucketResult><Contents>`}, http.StatusOK, http.StatusOK, 100, -1, clierrors.CodeAPIError},
		{"first page 404 is NOT_FOUND", []string{`<Error><Code>NoSuchBucket</Code><Message>gone</Message></Error>`}, http.StatusNotFound, http.StatusOK, 100, -1, clierrors.CodeNotFound},
		{"broken second page 404 is API_ERROR", []string{page1, `<Error><Code>NoSuchBucket</Code><Message>gone</Message></Error>`}, http.StatusOK, http.StatusNotFound, 100, -1, clierrors.CodeAPIError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads++
				if reads == 1 && tc.stat1 != http.StatusOK {
					w.WriteHeader(tc.stat1)
				} else if reads == 2 {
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
			got, err := c.ListObjects(context.Background(), "demo-bucket", "", tc.maxKeys)
			if tc.want < 0 {
				if err == nil || got != nil || clierrors.Reason(err) != tc.wantCode {
					t.Fatalf("got=%v err=%v (reason=%s), want nil and %s", got, err, clierrors.Reason(err), tc.wantCode)
				}
				return
			}
			if err != nil || len(got) != tc.want {
				t.Fatalf("got=%v err=%v, want %d", got, err, tc.want)
			}
			if tc.name == "valid two pages" && got[1].Key != "b.txt" {
				t.Errorf("second object = %+v, want b.txt", got[1])
			}
		})
	}
}

func TestS3List_FormatViolationIsNotRetried(t *testing.T) {
	retry, unit := minio.MaxRetry, minio.DefaultRetryUnit
	minio.MaxRetry, minio.DefaultRetryUnit = 2, 0
	t.Cleanup(func() { minio.MaxRetry, minio.DefaultRetryUnit = retry, unit })

	const bucketsOK = `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets></ListAllMyBucketsResult>`
	const page1 = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>true</IsTruncated><NextContinuationToken>p2</NextContinuationToken><Contents><Key>a.txt</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`
	const page2 = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>false</IsTruncated><Contents><Key>b.txt</Key><Size>2</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents></ListBucketResult>`

	for _, tc := range []struct {
		name         string
		listObjects  bool
		status       int
		contentRange string
		wantRequests int
	}{
		{"buckets 206 not retried", false, http.StatusPartialContent, "", 1},
		{"buckets Content-Range not retried", false, http.StatusOK, "bytes 0-10/20", 1},
		{"objects second page 206 not retried", true, http.StatusPartialContent, "", 2},
		{"objects second page Content-Range not retried", true, http.StatusOK, "bytes 0-10/20", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if !tc.listObjects {
					if calls == 1 {
						if tc.contentRange != "" {
							w.Header().Set("Content-Range", tc.contentRange)
						}
						w.WriteHeader(tc.status)
					}
					_, _ = w.Write([]byte(bucketsOK))
					return
				}
				if calls == 1 {
					_, _ = w.Write([]byte(page1))
					return
				}
				if calls == 2 {
					if tc.contentRange != "" {
						w.Header().Set("Content-Range", tc.contentRange)
					}
					w.WriteHeader(tc.status)
				}
				_, _ = w.Write([]byte(page2))
			}))
			defer srv.Close()

			c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
			if err != nil {
				t.Fatal(err)
			}
			if !tc.listObjects {
				got, err := c.ListBuckets(context.Background())
				if err == nil || got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("got=%v err=%v (reason=%s), want nil and API_ERROR", got, err, clierrors.Reason(err))
				}
			} else {
				got, err := c.ListObjects(context.Background(), "demo-bucket", "", 100)
				if err == nil || got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("got=%v err=%v (reason=%s), want nil and API_ERROR", got, err, clierrors.Reason(err))
				}
			}
			if calls != tc.wantRequests {
				t.Fatalf("requests = %d, want %d (must not retry format violation)", calls, tc.wantRequests)
			}
		})
	}
}

func TestListObjects_ContextCanceled(t *testing.T) {
	const page1 = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>true</IsTruncated><NextContinuationToken>p2</NextContinuationToken><Contents><Key>a.txt</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`
	const page2 = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><IsTruncated>false</IsTruncated><Contents><Key>b.txt</Key><Size>2</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents></ListBucketResult>`

	t.Run("canceled_before_first_get", func(t *testing.T) {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = w.Write([]byte(page2))
		}))
		defer srv.Close()

		c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := c.ListObjects(ctx, "demo-bucket", "", 100)
		if !errors.Is(err, context.Canceled) || got != nil {
			t.Fatalf("got=%v err=%v, want nil and context.Canceled", got, err)
		}
		if calls != 0 {
			t.Fatalf("expected 0 HTTP calls on pre-canceled ctx, got %d", calls)
		}
	})

	t.Run("canceled_between_pages", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				_, _ = w.Write([]byte(page1))
				cancel()
				return
			}
			_, _ = w.Write([]byte(page2))
		}))
		defer srv.Close()

		c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ListObjects(ctx, "demo-bucket", "", 100)
		if !errors.Is(err, context.Canceled) || got != nil {
			t.Fatalf("got=%v err=%v, want nil and context.Canceled (must discard partial page 1)", got, err)
		}
	})
}

func makeListBucketPageXML(bucket string, keys []string, nextToken string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>`)
	b.WriteString(bucket)
	b.WriteString(`</Name><KeyCount>`)
	b.WriteString(strconv.Itoa(len(keys)))
	b.WriteString(`</KeyCount><IsTruncated>`)
	if nextToken != "" {
		b.WriteString(`true</IsTruncated><NextContinuationToken>`)
		b.WriteString(nextToken)
		b.WriteString(`</NextContinuationToken>`)
	} else {
		b.WriteString(`false</IsTruncated>`)
	}
	for _, k := range keys {
		b.WriteString(`<Contents><Key>`)
		b.WriteString(k)
		b.WriteString(`</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents>`)
	}
	b.WriteString(`</ListBucketResult>`)
	return b.String()
}

func TestListAllObjects_FullPage1000AndBounds(t *testing.T) {
	page1Keys := make([]string, 1000)
	page1Keys[0] = "target"
	for i := 1; i < 1000; i++ {
		page1Keys[i] = fmt.Sprintf("target/%04d", i)
	}
	page1 := makeListBucketPageXML("demo-bucket", page1Keys, "p2")
	page2OK := makeListBucketPageXML("demo-bucket", []string{"target/1000", "target/1001"}, "")

	t.Run("full_page_1000_then_valid_final_page", func(t *testing.T) {
		var reads int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reads++
			if reads == 1 {
				_, _ = w.Write([]byte(page1))
				return
			}
			if tok := r.URL.Query().Get("continuation-token"); tok != "p2" {
				t.Errorf("page 2 continuation-token = %q, want p2", tok)
			}
			_, _ = w.Write([]byte(page2OK))
		}))
		defer srv.Close()

		c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ListAllObjects(context.Background(), "demo-bucket", "target")
		if err != nil || len(got) != 1002 || reads != 2 {
			t.Fatalf("ListAllObjects: len=%d reads=%d err=%v, want 1002, 2, nil", len(got), reads, err)
		}

		// User-facing bounded ListObjects still stops at the default display limit of 1000.
		reads = 0
		bounded, err := c.ListObjects(context.Background(), "demo-bucket", "target", 0)
		if err != nil || len(bounded) != 1000 || reads != 1 {
			t.Fatalf("ListObjects(0): len=%d reads=%d err=%v, want 1000, 1, nil", len(bounded), reads, err)
		}
	})

	t.Run("full_page_1000_then_404_page2_is_api_error", func(t *testing.T) {
		var reads int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reads++
			if reads == 1 {
				_, _ = w.Write([]byte(page1))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchBucket</Code><Message>gone</Message></Error>`))
		}))
		defer srv.Close()

		c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ListAllObjects(context.Background(), "demo-bucket", "target")
		if err == nil || got != nil || clierrors.Reason(err) != clierrors.CodeAPIError || reads != 2 {
			t.Fatalf("ListAllObjects 404 on page 2: got=%v reads=%d err=%v (reason=%s), want nil, 2, API_ERROR",
				got, reads, err, clierrors.Reason(err))
		}
	})

	t.Run("exceeding_page_limit_fails_closed", func(t *testing.T) {
		oldPages := maxS3ListPages
		maxS3ListPages = 2
		t.Cleanup(func() { maxS3ListPages = oldPages })

		var reads int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reads++
			_, _ = w.Write([]byte(makeListBucketPageXML("demo-bucket", []string{fmt.Sprintf("k-%d", reads)}, fmt.Sprintf("tok-%d", reads+1))))
		}))
		defer srv.Close()

		c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ListAllObjects(context.Background(), "demo-bucket", "")
		if err == nil || got != nil || clierrors.Reason(err) != clierrors.CodeAPIError || reads != 2 {
			t.Fatalf("exceeding page limit: got=%v reads=%d err=%v (reason=%s), want nil, 2, API_ERROR",
				got, reads, err, clierrors.Reason(err))
		}
	})

	t.Run("exceeding_key_limit_fails_closed", func(t *testing.T) {
		oldKeys := maxS3ListKeys
		maxS3ListKeys = 3
		t.Cleanup(func() { maxS3ListKeys = oldKeys })

		var reads int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reads++
			_, _ = w.Write([]byte(makeListBucketPageXML("demo-bucket", []string{"a", "b", "c", "d"}, "")))
		}))
		defer srv.Close()

		c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ListAllObjects(context.Background(), "demo-bucket", "")
		if err == nil || got != nil || clierrors.Reason(err) != clierrors.CodeAPIError || reads != 1 {
			t.Fatalf("exceeding key limit: got=%v reads=%d err=%v (reason=%s), want nil, 1, API_ERROR",
				got, reads, err, clierrors.Reason(err))
		}
	})
}
