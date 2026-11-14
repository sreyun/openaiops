package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// BackupRemoteConfig uploads dumps to S3-compatible object storage (AWS S3 / Aliyun OSS / MinIO).
type BackupRemoteConfig struct {
	Enabled   bool   `json:"enabled"`
	Endpoint  string `json:"endpoint,omitempty"` // e.g. https://s3.amazonaws.com or https://oss-cn-hangzhou.aliyuncs.com
	Bucket    string `json:"bucket,omitempty"`
	Region    string `json:"region,omitempty"`
	AccessKey string `json:"access_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`
	Prefix    string `json:"prefix,omitempty"`
	Provider  string `json:"provider,omitempty"` // s3 | oss (both use SigV4 path-style/virtual-host)
}

// Remote upload streams the artifact from disk. It used to io.ReadAll the whole
// file (plus a second full-size copy for the payload hash) before one PUT: with
// 12 months of flow_records or a 90-day VM export that is several GB of RAM on
// the daily schedule (OOM-killing the control plane), a single PUT cannot exceed
// 5 GiB at all, and a fixed 10-minute client timeout failed large uploads anyway.
const (
	// Files above this go through S3 multipart upload (required above 5 GiB).
	s3MultipartThreshold int64 = 64 << 20
	// s3MinPartSize is S3's lower bound for every part but the last.
	s3MinPartSize     int64 = 8 << 20
	s3DefaultPartSize       = s3MultipartThreshold
	s3MaxParts              = 10000
	// Per-request deadline = base + bytes / s3MinThroughput, instead of one
	// fixed timeout for the whole object.
	s3RequestBaseTimeout       = 5 * time.Minute
	s3MinThroughput      int64 = 256 << 10 // bytes per second
)

// uploadBackupRemote uploads localPath as objectName. sum/size are the SHA-256
// (hex) and size the caller already computed; they are re-derived when missing
// or stale, so the file is never buffered in memory.
func (s *Server) uploadBackupRemote(localPath, objectName, sum string, size int64) error {
	cfg := s.cfg.BackupCfg().Remote
	if !cfg.Enabled {
		return nil
	}
	cfg.Endpoint = strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	cfg.Bucket = strings.TrimSpace(cfg.Bucket)
	cfg.AccessKey = strings.TrimSpace(cfg.AccessKey)
	cfg.SecretKey = strings.TrimSpace(cfg.SecretKey)
	if cfg.Endpoint == "" || cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return fmt.Errorf("remote backup incomplete: endpoint/bucket/access_key/secret_key required")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	key := strings.Trim(cfg.Prefix, "/")
	if key != "" {
		key += "/"
	}
	key += objectName
	return s3UploadFile(s3HTTPClient(), cfg, key, localPath, sum, size)
}

// s3UploadFile streams one local file to cfg's bucket under key.
func s3UploadFile(cli *http.Client, cfg BackupRemoteConfig, key, localPath, sum string, size int64) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() != size || len(sum) != 64 {
		size = st.Size()
		if sum, err = sectionSHA256(f, 0, size); err != nil {
			return err
		}
	}
	if size <= s3MultipartThreshold {
		err = s3PutObjectFile(cli, cfg, key, f, size, strings.ToLower(sum))
	} else {
		err = s3MultipartUploadFile(cli, cfg, key, f, size, s3PartSizeFor(size))
	}
	if err == nil {
		slog.Info("backup uploaded to remote object storage", "bucket", cfg.Bucket, "key", key, "bytes", size)
	}
	return err
}

// s3HTTPClient bounds connection setup and the wait for response headers, but
// not the transfer itself (each request carries a size-scaled deadline).
func s3HTTPClient() *http.Client {
	var tr *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	tr.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = 30 * time.Second
	tr.ResponseHeaderTimeout = 5 * time.Minute
	return &http.Client{Transport: tr}
}

func s3RequestTimeout(size int64) time.Duration {
	if size < 0 {
		size = 0
	}
	return s3RequestBaseTimeout + time.Duration(size/s3MinThroughput)*time.Second
}

func sectionSHA256(f io.ReaderAt, off, n int64) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, off, n)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// s3ObjectURL is the object URL for key (path-style or virtual-hosted).
func s3ObjectURL(cfg BackupRemoteConfig, key string) *url.URL {
	host, pathStyle := s3HostAndPath(cfg)
	u := &url.URL{Scheme: "https", Host: host, Path: "/" + key}
	if strings.HasPrefix(cfg.Endpoint, "http://") {
		u.Scheme = "http"
	}
	if pathStyle {
		u.Path = "/" + cfg.Bucket + "/" + key
	}
	return u
}

// s3Do sends one signed request. body is an io.ReaderAt section [off, off+n)
// (nil for an empty body) so retries/redirects can re-read it via GetBody.
func s3Do(cli *http.Client, cfg BackupRemoteConfig, method string, u *url.URL, query url.Values,
	body io.ReaderAt, off, n int64, payloadHash string, contentType string) (*http.Response, error) {
	return s3DoTimeout(cli, cfg, method, u, query, body, off, n, payloadHash, contentType, s3RequestTimeout(n))
}

// s3CompleteTimeout bounds CompleteMultipartUpload, which S3 may spend minutes
// processing for a large object although its own body is tiny.
const s3CompleteTimeout = 30 * time.Minute

func s3DoTimeout(cli *http.Client, cfg BackupRemoteConfig, method string, u *url.URL, query url.Values,
	body io.ReaderAt, off, n int64, payloadHash string, contentType string, timeout time.Duration) (*http.Response, error) {
	uu := *u
	uu.RawQuery = awsCanonicalQuery(query)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	var rdr io.Reader
	if body != nil && n > 0 {
		rdr = io.NewSectionReader(body, off, n)
	}
	req, err := http.NewRequestWithContext(ctx, method, uu.String(), rdr)
	if err != nil {
		cancel()
		return nil, err
	}
	if rdr != nil {
		req.ContentLength = n
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(io.NewSectionReader(body, off, n)), nil
		}
	} else {
		req.ContentLength = 0
		req.Body = http.NoBody
		req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if err := signAWSv4Hash(req, payloadHash, cfg.AccessKey, cfg.SecretKey, cfg.Region, "s3", time.Now()); err != nil {
		cancel()
		return nil, err
	}
	resp, err := cli.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func s3HTTPError(op string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("remote %s HTTP %d: %s", op, resp.StatusCode, truncateRunes(string(b), 200))
}

// s3PutObjectFile uploads [0,size) of f with one PUT.
func s3PutObjectFile(cli *http.Client, cfg BackupRemoteConfig, key string, f io.ReaderAt, size int64, payloadHash string) error {
	resp, err := s3Do(cli, cfg, http.MethodPut, s3ObjectURL(cfg, key), nil, f, 0, size, payloadHash, "application/octet-stream")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return s3HTTPError("upload", resp)
	}
	return nil
}

// s3PartSizeFor picks a part size that keeps the upload within S3's part limit.
func s3PartSizeFor(size int64) int64 {
	part := s3DefaultPartSize
	if need := (size + s3MaxParts - 1) / s3MaxParts; need > part {
		const mib = 1 << 20
		part = (need + mib - 1) / mib * mib
	}
	if part < s3MinPartSize {
		part = s3MinPartSize
	}
	return part
}

type s3CompletedPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

// s3MultipartUploadFile uploads f in parts (initiate → upload parts → complete),
// aborting the upload on any failure so no orphaned parts keep accruing cost.
func s3MultipartUploadFile(cli *http.Client, cfg BackupRemoteConfig, key string, f io.ReaderAt, size, partSize int64) (err error) {
	if partSize <= 0 {
		return fmt.Errorf("invalid multipart part size %d", partSize)
	}
	u := s3ObjectURL(cfg, key)
	emptyHash := sha256Hex("")

	resp, err := s3Do(cli, cfg, http.MethodPost, u, url.Values{"uploads": {""}}, nil, 0, 0, emptyHash, "application/octet-stream")
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return s3HTTPError("multipart initiate", resp)
	}
	var initRes struct {
		UploadID string `xml:"UploadId"`
	}
	derr := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&initRes)
	resp.Body.Close()
	if derr != nil || strings.TrimSpace(initRes.UploadID) == "" {
		return fmt.Errorf("remote multipart initiate: no UploadId in response (%v)", derr)
	}
	uploadID := strings.TrimSpace(initRes.UploadID)
	defer func() {
		if err == nil {
			return
		}
		if resp, aerr := s3Do(cli, cfg, http.MethodDelete, u, url.Values{"uploadId": {uploadID}}, nil, 0, 0, emptyHash, ""); aerr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
		} else {
			slog.Warn("abort multipart upload failed", "key", key, "err", aerr)
		}
	}()

	var parts []s3CompletedPart
	for off, num := int64(0), 1; off < size; off, num = off+partSize, num+1 {
		n := partSize
		if off+n > size {
			n = size - off
		}
		sum, herr := sectionSHA256(f, off, n)
		if herr != nil {
			return herr
		}
		q := url.Values{"partNumber": {strconv.Itoa(num)}, "uploadId": {uploadID}}
		presp, perr := s3Do(cli, cfg, http.MethodPut, u, q, f, off, n, sum, "")
		if perr != nil {
			return fmt.Errorf("remote multipart part %d: %w", num, perr)
		}
		if presp.StatusCode >= 300 {
			e := s3HTTPError(fmt.Sprintf("multipart part %d", num), presp)
			presp.Body.Close()
			return e
		}
		etag := presp.Header.Get("ETag")
		_, _ = io.Copy(io.Discard, io.LimitReader(presp.Body, 4096))
		presp.Body.Close()
		if etag == "" {
			return fmt.Errorf("remote multipart part %d: missing ETag", num)
		}
		parts = append(parts, s3CompletedPart{PartNumber: num, ETag: etag})
	}

	var buf bytes.Buffer
	buf.WriteString("<CompleteMultipartUpload>")
	for _, p := range parts {
		buf.WriteString("<Part><PartNumber>" + strconv.Itoa(p.PartNumber) + "</PartNumber><ETag>")
		if xerr := xml.EscapeText(&buf, []byte(p.ETag)); xerr != nil {
			return xerr
		}
		buf.WriteString("</ETag></Part>")
	}
	buf.WriteString("</CompleteMultipartUpload>")
	body := buf.Bytes()
	cresp, err := s3DoTimeout(cli, cfg, http.MethodPost, u, url.Values{"uploadId": {uploadID}}, bytes.NewReader(body), 0, int64(len(body)),
		sha256Hex(string(body)), "application/xml", s3CompleteTimeout)
	if err != nil {
		return fmt.Errorf("remote multipart complete: %w", err)
	}
	defer cresp.Body.Close()
	if cresp.StatusCode >= 300 {
		return s3HTTPError("multipart complete", cresp)
	}
	// S3 may answer CompleteMultipartUpload with 200 and an <Error> document.
	tail, _ := io.ReadAll(io.LimitReader(cresp.Body, 64<<10))
	if bytes.Contains(tail, []byte("<Error>")) {
		return fmt.Errorf("remote multipart complete failed: %s", truncateRunes(string(tail), 200))
	}
	return nil
}

func s3HostAndPath(cfg BackupRemoteConfig) (host string, pathStyle bool) {
	ep := strings.TrimPrefix(strings.TrimPrefix(cfg.Endpoint, "https://"), "http://")
	ep = strings.TrimRight(ep, "/")
	// Virtual-hosted: bucket.s3.region.amazonaws.com — use path-style for custom endpoints (MinIO/OSS).
	if strings.Contains(ep, "amazonaws.com") && !strings.Contains(ep, "s3.") {
		return cfg.Bucket + "." + ep, false
	}
	if strings.HasPrefix(ep, "s3.") || strings.Contains(ep, ".s3.") {
		return cfg.Bucket + "." + ep, false
	}
	return ep, true
}

// awsURIEncode is SigV4's UriEncode: everything but A-Z a-z 0-9 - _ . ~ is
// percent-encoded with upper-case hex (space → %20).
func awsURIEncode(s string) string {
	const hexd = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexd[c>>4])
		b.WriteByte(hexd[c&15])
	}
	return b.String()
}

// awsCanonicalQuery is the SigV4 canonical query string (also used verbatim as
// the request's RawQuery so what is signed is exactly what is sent).
func awsCanonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(q))
	for k, vs := range q {
		if len(vs) == 0 {
			vs = []string{""}
		}
		for _, v := range vs {
			pairs = append(pairs, awsURIEncode(k)+"="+awsURIEncode(v))
		}
	}
	sort.Strings(pairs)
	return strings.Join(pairs, "&")
}

func signAWSv4(req *http.Request, payload []byte, accessKey, secretKey, region, service string) error {
	return signAWSv4Hash(req, sha256Hex(string(payload)), accessKey, secretKey, region, service, time.Now())
}

// signAWSv4Hash signs req with SigV4 given the hex SHA-256 of its payload, so a
// streamed body never has to be held in memory to be signed.
func signAWSv4Hash(req *http.Request, payloadHash, accessKey, secretKey, region, service string, now time.Time) error {
	t := now.UTC()
	amzDate := t.Format("20060102T150405Z")
	dateStamp := t.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if req.Header.Get("Host") == "" {
		req.Header.Set("Host", req.URL.Host)
	}
	canonicalHeaders := "host:" + req.URL.Host + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n"
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalRequest := strings.Join([]string{
		req.Method, canonicalURI, awsCanonicalQuery(req.URL.Query()), canonicalHeaders, signedHeaders, payloadHash,
	}, "\n")
	credentialScope := dateStamp + "/" + region + "/" + service + "/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, credentialScope, sha256Hex(canonicalRequest),
	}, "\n")
	signingKey := awsS3SigningKey(secretKey, dateStamp, region, service)
	signature := hex.EncodeToString(hmacSHA256Bytes(signingKey, stringToSign))
	req.Header.Set("Authorization",
		"AWS4-HMAC-SHA256 Credential="+accessKey+"/"+credentialScope+
			", SignedHeaders="+signedHeaders+", Signature="+signature)
	return nil
}

func awsS3SigningKey(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256Bytes([]byte("AWS4"+secret), dateStamp)
	kRegion := hmacSHA256Bytes(kDate, region)
	kService := hmacSHA256Bytes(kRegion, service)
	return hmacSHA256Bytes(kService, "aws4_request")
}
