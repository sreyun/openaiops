package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSignAWSv4HashMatchesAWSQueryVectors pins SigV4 query-string signing
// (needed by multipart: ?uploads, ?partNumber&uploadId) against the examples in
// the AWS S3 SigV4 documentation.
func TestSignAWSv4HashMatchesAWSQueryVectors(t *testing.T) {
	const ak, sk = "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	empty := sha256Hex("")
	for _, tc := range []struct{ url, sig string }{
		{"https://examplebucket.s3.amazonaws.com/?lifecycle", "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"},
		{"https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	} {
		req, err := http.NewRequest(http.MethodGet, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := signAWSv4Hash(req, empty, ak, sk, "us-east-1", "s3", now); err != nil {
			t.Fatal(err)
		}
		auth := req.Header.Get("Authorization")
		if !strings.HasSuffix(auth, "Signature="+tc.sig) {
			t.Fatalf("%s: signature mismatch\n got: %s\nwant: …Signature=%s", tc.url, auth, tc.sig)
		}
	}
}

// fakeS3 is a minimal path-style S3 endpoint that checks every request's
// declared payload hash against the bytes actually received.
type fakeS3 struct {
	mu        sync.Mutex
	objects   map[string][]byte
	parts     map[int][]byte
	failPart  int
	aborted   bool
	completed bool
	puts      int
	badHash   []string
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	sum := sha256.Sum256(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		http.Error(w, "unsigned", http.StatusForbidden)
		return
	}
	if got := r.Header.Get("X-Amz-Content-Sha256"); got != hex.EncodeToString(sum[:]) {
		f.badHash = append(f.badHash, r.Method+" "+r.URL.String())
		http.Error(w, "XAmzContentSHA256Mismatch", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		fmt.Fprint(w, `<?xml version="1.0"?><InitiateMultipartUploadResult><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`)
	case r.Method == http.MethodPut && q.Get("uploadId") == "up-1":
		n, _ := strconv.Atoi(q.Get("partNumber"))
		if n == f.failPart {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		f.parts[n] = body
		w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, n))
	case r.Method == http.MethodPost && q.Get("uploadId") == "up-1":
		var c struct {
			Parts []struct {
				PartNumber int
				ETag       string
			} `xml:"Part"`
		}
		if err := xml.Unmarshal(body, &c); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var all []byte
		for i, p := range c.Parts {
			if p.PartNumber != i+1 || p.ETag != fmt.Sprintf(`"etag-%d"`, p.PartNumber) {
				http.Error(w, "bad part list", http.StatusBadRequest)
				return
			}
			all = append(all, f.parts[p.PartNumber]...)
		}
		f.objects[r.URL.Path] = all
		f.completed = true
		fmt.Fprint(w, `<CompleteMultipartUploadResult><ETag>"x"</ETag></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodDelete && q.Get("uploadId") == "up-1":
		f.aborted = true
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		f.puts++
		f.objects[r.URL.Path] = body
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
	}
}

func newFakeS3(t *testing.T) (*fakeS3, BackupRemoteConfig) {
	t.Helper()
	f := &fakeS3{objects: map[string][]byte{}, parts: map[int][]byte{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, BackupRemoteConfig{Enabled: true, Endpoint: srv.URL, Bucket: "bk", Region: "us-east-1", AccessKey: "AK", SecretKey: "SK"}
}

// TestS3UploadFileStreamsSinglePut: the small-file path streams the file with
// the precomputed SHA-256 as payload hash instead of reading it into memory.
func TestS3UploadFileStreamsSinglePut(t *testing.T) {
	f, cfg := newFakeS3(t)
	data := bytes.Repeat([]byte("pgdump-"), 1000)
	p := filepath.Join(t.TempDir(), "aiops-pg-x.dump")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum, size, err := fileSHA256(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s3UploadFile(s3HTTPClient(), cfg, "pre/aiops-pg-x.dump", p, sum, size); err != nil {
		t.Fatal(err)
	}
	if got := f.objects["/bk/pre/aiops-pg-x.dump"]; !bytes.Equal(got, data) || f.puts != 1 || len(f.badHash) != 0 {
		t.Fatalf("single PUT wrong: puts=%d badHash=%v len=%d", f.puts, f.badHash, len(got))
	}
	// A stale caller-supplied checksum (file changed size) is recomputed, not trusted.
	if err := s3UploadFile(s3HTTPClient(), cfg, "pre/again.dump", p, sum, size+1); err != nil {
		t.Fatalf("stale size must trigger a re-hash: %v", err)
	}
}

// TestS3MultipartUploadAssemblesParts: large artifacts go through multipart
// upload, each part signed with its own payload hash, completed in order.
func TestS3MultipartUploadAssemblesParts(t *testing.T) {
	f, cfg := newFakeS3(t)
	data := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	if err := s3MultipartUploadFile(s3HTTPClient(), cfg, "big.native.gz", bytes.NewReader(data), int64(len(data)), 10); err != nil {
		t.Fatal(err)
	}
	if !f.completed || f.aborted || len(f.badHash) != 0 {
		t.Fatalf("completed=%v aborted=%v badHash=%v", f.completed, f.aborted, f.badHash)
	}
	keys := make([]int, 0, len(f.parts))
	for k := range f.parts {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	if len(keys) != 4 {
		t.Fatalf("want 4 parts of ≤10 bytes, got %v", keys)
	}
	if got := f.objects["/bk/big.native.gz"]; !bytes.Equal(got, data) {
		t.Fatalf("assembled object mismatch: %q", got)
	}
}

// TestS3MultipartUploadAbortsOnPartFailure: a failed part aborts the upload so
// no orphaned parts are left behind.
func TestS3MultipartUploadAbortsOnPartFailure(t *testing.T) {
	f, cfg := newFakeS3(t)
	f.failPart = 2
	data := bytes.Repeat([]byte("x"), 25)
	err := s3MultipartUploadFile(s3HTTPClient(), cfg, "big.native.gz", bytes.NewReader(data), int64(len(data)), 10)
	if err == nil {
		t.Fatal("expected failure")
	}
	if !f.aborted || f.completed {
		t.Fatalf("failed upload must be aborted, aborted=%v completed=%v", f.aborted, f.completed)
	}
}

func TestS3PartSizeForStaysWithinPartLimit(t *testing.T) {
	if got := s3PartSizeFor(100 << 20); got != s3DefaultPartSize {
		t.Fatalf("default part size expected, got %d", got)
	}
	huge := int64(2) << 40 // 2 TiB
	ps := s3PartSizeFor(huge)
	if (huge+ps-1)/ps > s3MaxParts {
		t.Fatalf("part size %d needs more than %d parts", ps, s3MaxParts)
	}
}
