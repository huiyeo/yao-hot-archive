package backup

import (
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	_ "modernc.org/sqlite"
)

const (
	defaultR2Region        = "auto"
	defaultR2KeyPrefix     = "backups/"
	defaultRetentionDays   = 30
	maxS3ErrorBodyBytes    = 4096
	maxS3ListResponseBytes = 4 << 20 // 4 MiB
)

// ErrR2NotConfigured is returned when R2 backup is triggered without complete credentials.
var ErrR2NotConfigured = errors.New("R2 备份未配置")

// R2Config configures Cloudflare R2 (S3-compatible) daily online SQLite backups.
type R2Config struct {
	Endpoint        string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	Region          string
	KeyPrefix       string
	RetentionDays   int
}

// Configured reports whether all required R2 endpoint, bucket, and credential fields are set.
func (c R2Config) Configured() bool {
	return strings.TrimSpace(c.Endpoint) != "" &&
		strings.TrimSpace(c.Bucket) != "" &&
		strings.TrimSpace(c.AccessKeyID) != "" &&
		strings.TrimSpace(c.SecretAccessKey) != ""
}

func (c R2Config) normalized() R2Config {
	out := c
	out.Endpoint = strings.TrimRight(strings.TrimSpace(out.Endpoint), "/")
	out.Bucket = strings.Trim(strings.TrimSpace(out.Bucket), "/")
	out.AccessKeyID = strings.TrimSpace(out.AccessKeyID)
	out.SecretAccessKey = strings.TrimSpace(out.SecretAccessKey)
	out.Region = strings.TrimSpace(out.Region)
	if out.Region == "" {
		out.Region = defaultR2Region
	}
	out.KeyPrefix = strings.TrimLeft(strings.TrimSpace(out.KeyPrefix), "/")
	if out.KeyPrefix == "" {
		out.KeyPrefix = defaultR2KeyPrefix
	}
	if !strings.HasSuffix(out.KeyPrefix, "/") {
		out.KeyPrefix += "/"
	}
	if out.RetentionDays <= 0 {
		out.RetentionDays = defaultRetentionDays
	}
	return out
}

// VerifyResult summarizes a restored SQLite snapshot integrity and readability check.
type VerifyResult struct {
	IntegrityCheck string `json:"integrity_check"`
	InterestCount  int    `json:"interest_count"`
	MaterialCount  int    `json:"material_count"`
	EventCount     int    `json:"event_count"`
}

// SnapshotBackupResult holds the outcome of one online backup upload + retention cleanup pass.
type SnapshotBackupResult struct {
	ObjectKey   string
	SizeBytes   int64
	DeletedKeys []string
	Verified    bool
	VerifyInfo  VerifyResult
}

// SnapshotSource is the minimal database boundary needed to export a consistent online SQLite snapshot.
type SnapshotSource interface {
	BackupToFile(ctx context.Context, destPath string) error
}

// R2Backuper exports online SQLite snapshots, verifies them, uploads gzipped copies to Cloudflare R2,
// and prunes remote snapshots older than RetentionDays.
type R2Backuper struct {
	source     SnapshotSource
	cfg        R2Config
	httpClient *http.Client
	clk        clock.Clock
}

// NewR2Backuper creates an R2 backup client using the injected http.Client and Clock seams.
func NewR2Backuper(source SnapshotSource, cfg R2Config, httpClient *http.Client, clk clock.Clock) *R2Backuper {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &R2Backuper{
		source:     source,
		cfg:        cfg.normalized(),
		httpClient: httpClient,
		clk:        clk,
	}
}

// Configured reports whether R2 credentials and bucket are configured.
func (b *R2Backuper) Configured() bool {
	return b != nil && b.cfg.Configured()
}

// Run executes an online SQLite backup, verifies the gzipped snapshot, uploads it to R2,
// and deletes remote objects under KeyPrefix older than RetentionDays.
func (b *R2Backuper) Run(ctx context.Context) (SnapshotBackupResult, error) {
	if !b.Configured() {
		return SnapshotBackupResult{}, ErrR2NotConfigured
	}

	tmpDir, err := os.MkdirTemp("", "yao-hot-backup-*")
	if err != nil {
		return SnapshotBackupResult{}, fmt.Errorf("create temp backup dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	rawPath := filepath.Join(tmpDir, "snapshot.db")
	gzPath := filepath.Join(tmpDir, "snapshot.db.gz")

	if err := b.source.BackupToFile(ctx, rawPath); err != nil {
		return SnapshotBackupResult{}, err
	}

	sizeBytes, shaHex, err := compressFileGzip(rawPath, gzPath)
	if err != nil {
		return SnapshotBackupResult{}, fmt.Errorf("compress sqlite snapshot: %w", err)
	}

	verifyInfo, err := VerifyGzipSQLiteBackupFile(ctx, gzPath)
	if err != nil {
		return SnapshotBackupResult{}, fmt.Errorf("verify sqlite snapshot: %w", err)
	}

	now := b.clk.Now()
	nowSH := now.In(clock.ShanghaiLocation)
	objectKey := fmt.Sprintf("%syao-hot-%s.db.gz", b.cfg.KeyPrefix, nowSH.Format("20060102-150405"))

	if err := b.putObjectFile(ctx, objectKey, gzPath, sizeBytes, shaHex, now); err != nil {
		return SnapshotBackupResult{}, fmt.Errorf("upload backup %s: %w", objectKey, err)
	}

	deletedKeys, err := b.pruneOldSnapshots(ctx, objectKey, now)
	if err != nil {
		return SnapshotBackupResult{
			ObjectKey: objectKey,
			SizeBytes: sizeBytes,
			Verified:  true,
			VerifyInfo: verifyInfo,
		}, fmt.Errorf("prune expired remote backups: %w", err)
	}

	return SnapshotBackupResult{
		ObjectKey:   objectKey,
		SizeBytes:   sizeBytes,
		DeletedKeys: deletedKeys,
		Verified:    true,
		VerifyInfo:  verifyInfo,
	}, nil
}

// VerifyGzipSQLiteBackupFile verifies a gzip-compressed SQLite snapshot file on disk.
func VerifyGzipSQLiteBackupFile(ctx context.Context, gzPath string) (VerifyResult, error) {
	f, err := os.Open(gzPath)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("open gzip backup: %w", err)
	}
	defer f.Close()
	return VerifyGzipSQLiteBackup(ctx, f)
}

// VerifyGzipSQLiteBackup decompresses a gzipped SQLite snapshot, runs PRAGMA integrity_check,
// and verifies core tables can be read cleanly.
func VerifyGzipSQLiteBackup(ctx context.Context, r io.Reader) (VerifyResult, error) {
	tmpDir, err := os.MkdirTemp("", "yao-hot-verify-*")
	if err != nil {
		return VerifyResult{}, fmt.Errorf("create temp verify dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	gzReader, err := gzip.NewReader(r)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("open gzip stream: %w", err)
	}
	defer gzReader.Close()

	dbPath := filepath.Join(tmpDir, "restored.db")
	outFile, err := os.Create(dbPath)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("create restored db file: %w", err)
	}
	if _, err := io.Copy(outFile, gzReader); err != nil {
		_ = outFile.Close()
		return VerifyResult{}, fmt.Errorf("decompress sqlite backup: %w", err)
	}
	if err := outFile.Close(); err != nil {
		return VerifyResult{}, fmt.Errorf("close restored db file: %w", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("open restored sqlite db: %w", err)
	}
	defer db.Close()

	var res VerifyResult
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check;").Scan(&res.IntegrityCheck); err != nil {
		return VerifyResult{}, fmt.Errorf("run integrity_check: %w", err)
	}
	if res.IntegrityCheck != "ok" {
		return res, fmt.Errorf("sqlite integrity_check failed: %s", res.IntegrityCheck)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(1) FROM interests").Scan(&res.InterestCount); err != nil {
		return res, fmt.Errorf("read restored interests: %w", err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(1) FROM materials").Scan(&res.MaterialCount); err != nil {
		return res, fmt.Errorf("read restored materials: %w", err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(1) FROM events").Scan(&res.EventCount); err != nil {
		return res, fmt.Errorf("read restored events: %w", err)
	}
	return res, nil
}

func compressFileGzip(srcPath, dstPath string) (int64, string, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return 0, "", err
	}
	defer in.Close()

	out, err := os.Create(dstPath)
	if err != nil {
		return 0, "", err
	}
	defer func() {
		if out != nil {
			_ = out.Close()
		}
	}()

	hasher := sha256.New()
	mw := io.MultiWriter(out, hasher)
	gz, err := gzip.NewWriterLevel(mw, gzip.DefaultCompression)
	if err != nil {
		return 0, "", err
	}
	if _, err := io.Copy(gz, in); err != nil {
		_ = gz.Close()
		return 0, "", err
	}
	if err := gz.Close(); err != nil {
		return 0, "", err
	}
	if err := out.Close(); err != nil {
		out = nil
		return 0, "", err
	}
	out = nil

	info, err := os.Stat(dstPath)
	if err != nil {
		return 0, "", err
	}
	return info.Size(), hex.EncodeToString(hasher.Sum(nil)), nil
}

func (b *R2Backuper) objectURL(key string) string {
	return b.cfg.Endpoint + "/" + b.cfg.Bucket + "/" + strings.TrimLeft(key, "/")
}

func (b *R2Backuper) putObjectFile(ctx context.Context, key, filePath string, sizeBytes int64, payloadSHA256 string, now time.Time) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, b.objectURL(key), f)
	if err != nil {
		return err
	}
	req.ContentLength = sizeBytes
	req.Header.Set("Content-Type", "application/gzip")
	signAWSV4Request(req, b.cfg.AccessKeyID, b.cfg.SecretAccessKey, b.cfg.Region, "s3", payloadSHA256, now)

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxS3ErrorBodyBytes))
		return fmt.Errorf("s3 PUT %s returned %d: %s", key, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

type listBucketResultXML struct {
	Contents []struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		Size         int64  `xml:"Size"`
	} `xml:"Contents"`
}

func (b *R2Backuper) pruneOldSnapshots(ctx context.Context, keepKey string, now time.Time) ([]string, error) {
	listURL := fmt.Sprintf("%s/%s?list-type=2&prefix=%s", b.cfg.Endpoint, b.cfg.Bucket, url.QueryEscape(b.cfg.KeyPrefix))
	emptyHash := sha256Hex(nil)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
	if err != nil {
		return nil, err
	}
	signAWSV4Request(req, b.cfg.AccessKeyID, b.cfg.SecretAccessKey, b.cfg.Region, "s3", emptyHash, now)

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxS3ErrorBodyBytes))
		return nil, fmt.Errorf("s3 LIST returned %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxS3ListResponseBytes))
	if err != nil {
		return nil, err
	}
	var parsed listBucketResultXML
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse s3 list xml: %w", err)
	}

	cutoff := now.Add(-time.Duration(b.cfg.RetentionDays) * 24 * time.Hour)
	var deleted []string
	for _, obj := range parsed.Contents {
		if obj.Key == "" || obj.Key == keepKey {
			continue
		}
		modTime, ok := parseS3Timestamp(obj.LastModified)
		if !ok || !modTime.Before(cutoff) {
			continue
		}
		if err := b.deleteObject(ctx, obj.Key, now); err != nil {
			return deleted, err
		}
		deleted = append(deleted, obj.Key)
	}
	sort.Strings(deleted)
	return deleted, nil
}

func (b *R2Backuper) deleteObject(ctx context.Context, key string, now time.Time) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, b.objectURL(key), nil)
	if err != nil {
		return err
	}
	signAWSV4Request(req, b.cfg.AccessKeyID, b.cfg.SecretAccessKey, b.cfg.Region, "s3", sha256Hex(nil), now)

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxS3ErrorBodyBytes))
		return fmt.Errorf("s3 DELETE %s returned %d: %s", key, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func parseS3Timestamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// signAWSV4Request signs an S3-compatible HTTP request using AWS Signature Version 4.
func signAWSV4Request(req *http.Request, accessKey, secretKey, region, service, payloadHash string, now time.Time) {
	utcNow := now.UTC()
	amzDate := utcNow.Format("20060102T150405Z")
	dateStamp := utcNow.Format("20060102")

	host := req.URL.Host
	req.Host = host
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := canonicalQueryString(req.URL.Query())
	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", host, payloadHash, amzDate)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	signingKey := deriveAWSV4SigningKey(secretKey, dateStamp, region, service)
	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
}

func canonicalQueryString(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, awsURIEncode(k)+"="+awsURIEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func awsURIEncode(s string) string {
	encoded := url.QueryEscape(s)
	encoded = strings.ReplaceAll(encoded, "+", "%20")
	encoded = strings.ReplaceAll(encoded, "*", "%2A")
	encoded = strings.ReplaceAll(encoded, "%7E", "~")
	return encoded
}

func deriveAWSV4SigningKey(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
