// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
)

const fixtureS3Key = "fixture-access"
const fixtureS3Secret = "fixture-secret-for-original-wiki"

type fixtureWikiBucket struct {
	endpoint               string
	mu                     sync.Mutex
	objects                map[string][]byte
	writes, reads, deletes int
}

func fixtureHMAC(key []byte, v string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(v))
	return h.Sum(nil)
}
func validFixtureSigV4(r *http.Request) bool {
	auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ")
	if !ok {
		return false
	}
	args := map[string]string{}
	for _, part := range strings.Split(auth, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return false
		}
		args[k] = v
	}
	parts := strings.Split(args["Credential"], "/")
	if len(parts) != 5 || parts[0] != fixtureS3Key || parts[2] != "us-east-1" || parts[3] != "s3" || parts[4] != "aws4_request" {
		return false
	}
	date := r.Header.Get("X-Amz-Date")
	if len(date) != 16 || date[:8] != parts[1] {
		return false
	}
	var headers strings.Builder
	for _, name := range strings.Split(args["SignedHeaders"], ";") {
		value := strings.Join(r.Header.Values(name), ",")
		switch name {
		case "host":
			value = r.Host
		case "content-length":
			value = strconv.FormatInt(r.ContentLength, 10)
		}
		if value == "" {
			return false
		}
		headers.WriteString(name + ":" + strings.Join(strings.Fields(value), " ") + "\n")
	}
	canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), r.URL.Query().Encode(), headers.String(), args["SignedHeaders"], r.Header.Get("X-Amz-Content-Sha256")}, "\n")
	hash := sha256.Sum256([]byte(canonical))
	signing := []byte("AWS4" + fixtureS3Secret)
	for _, v := range parts[1:] {
		signing = fixtureHMAC(signing, v)
	}
	expected := fixtureHMAC(signing, strings.Join([]string{"AWS4-HMAC-SHA256", date, strings.Join(parts[1:], "/"), hex.EncodeToString(hash[:])}, "\n"))
	got, e := hex.DecodeString(args["Signature"])
	return e == nil && hmac.Equal(expected, got)
}
func newFixtureWikiBucket(t *testing.T) *fixtureWikiBucket {
	t.Helper()
	b := &fixtureWikiBucket{objects: map[string][]byte{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !validFixtureSigV4(r) {
			t.Errorf("invalid SigV4 on isolated object request: %s", r.Method)
			http.Error(w, "unsigned", 403)
			return
		}
		if r.Method == "GET" && strings.TrimSuffix(r.URL.Path, "/") == "/wiki-test" && r.URL.Query().Has("versioning") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></VersioningConfiguration>`)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/wiki-test/") {
			t.Errorf("unexpected object bucket")
			w.WriteHeader(404)
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		path := r.URL.Path
		switch r.Method {
		case "PUT":
			body, e := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			if e == nil && strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
				body, e = io.ReadAll(httputil.NewChunkedReader(bytes.NewReader(body)))
			}
			if e != nil || len(body) < 4 || !bytes.HasPrefix(body, []byte{0xff, 0xd8, 0xff}) {
				t.Errorf("invalid avatar object payload: %d, %v", len(body), e)
				w.WriteHeader(400)
				return
			}
			b.objects[path] = body
			b.writes++
			w.Header().Set("ETag", fmt.Sprintf("\"%x\"", md5.Sum(body)))
			w.WriteHeader(200)
		case "HEAD", "GET":
			data, ok := b.objects[path]
			if !ok {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(404)
				_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
				return
			}
			b.reads++
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("ETag", fmt.Sprintf("\"%x\"", md5.Sum(data)))
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			if r.Method == "GET" {
				_, _ = w.Write(data)
			}
		case "DELETE":
			delete(b.objects, path)
			b.deletes++
			w.WriteHeader(204)
		default:
			w.WriteHeader(405)
		}
	}))
	t.Cleanup(server.Close)
	b.endpoint = server.URL
	return b
}
func (b *fixtureWikiBucket) client(t *testing.T) *storage.S3 {
	t.Helper()
	s, e := storage.NewS3(storage.S3Options{Endpoint: b.endpoint, Bucket: "wiki-test", Region: "us-east-1", AccessKey: fixtureS3Key, SecretKey: fixtureS3Secret})
	if e != nil {
		t.Fatal(e)
	}
	return s
}
