package database

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// CloudflareVideoStorage uploads lesson videos to Cloudflare R2 or Cloudflare Stream
// and returns the final public/playback URL and storage key.
type CloudflareVideoStorage struct {
	AccountID          string
	Bucket             string
	AccessKeyID        string
	SecretAccessKey    string
	Endpoint           string
	PublicVideoBaseURL string
	StreamAPIToken     string
	HTTPClient         *http.Client
}

func NewCloudflareVideoStorage(accountID, bucket, accessKey, secretKey, endpoint, publicBase, streamToken string) *CloudflareVideoStorage {
	return &CloudflareVideoStorage{
		AccountID:          strings.TrimSpace(accountID),
		Bucket:             strings.TrimSpace(bucket),
		AccessKeyID:        strings.TrimSpace(accessKey),
		SecretAccessKey:    strings.TrimSpace(secretKey),
		Endpoint:           strings.TrimRight(strings.TrimSpace(endpoint), "/"),
		PublicVideoBaseURL: strings.TrimRight(strings.TrimSpace(publicBase), "/"),
		StreamAPIToken:     strings.TrimSpace(streamToken),
		HTTPClient:         &http.Client{Timeout: 5 * time.Minute},
	}
}

func (c *CloudflareVideoStorage) IsR2Configured() bool {
	return c != nil && c.Bucket != "" && c.AccessKeyID != "" && c.SecretAccessKey != "" && c.Endpoint != ""
}

func (c *CloudflareVideoStorage) IsStreamConfigured() bool {
	return c != nil && c.AccountID != "" && c.StreamAPIToken != ""
}

// UploadVideo uploads video bytes to Cloudflare Stream or Cloudflare R2,
// returning (publicURL, storageKey, error).
func (c *CloudflareVideoStorage) UploadVideo(ctx context.Context, objectKey string, contentType string, data []byte) (string, string, error) {
	if len(data) == 0 {
		return "", "", fmt.Errorf("empty video payload")
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = "video/mp4"
	}

	if c.IsR2Configured() {
		return c.uploadToR2(ctx, objectKey, contentType, data)
	}
	if c.IsStreamConfigured() {
		return c.uploadToStream(ctx, filepath.Base(objectKey), data)
	}

	// Local staging fallback when Cloudflare credentials are not configured in local dev
	if os.Getenv("ENV") != "production" {
		localDir := filepath.Join("uploads", "videos")
		if err := os.MkdirAll(localDir, 0755); err != nil {
			return "", "", fmt.Errorf("video storage unavailable")
		}
		safeName := strings.ReplaceAll(objectKey, "/", "_")
		fullPath := filepath.Join(localDir, safeName)
		if err := os.WriteFile(fullPath, data, 0644); err != nil {
			return "", "", fmt.Errorf("failed to store video")
		}
		return "/api/v1/media/videos/" + url.PathEscape(safeName), safeName, nil
	}

	return "", "", fmt.Errorf("video storage service not configured")
}

func (c *CloudflareVideoStorage) uploadToStream(ctx context.Context, filename string, data []byte) (string, string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return "", "", err
	}
	if _, err := io.Copy(part, bytes.NewReader(data)); err != nil {
		return "", "", err
	}
	if err := writer.Close(); err != nil {
		return "", "", err
	}

	endpoint := fmt.Sprintf("https://api.cloudflare.com/client/v4/accounts/%s/stream", url.PathEscape(c.AccountID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.StreamAPIToken)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("failed to upload video")
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("video upload rejected (%d)", resp.StatusCode)
	}

	var parsed struct {
		Success bool `json:"success"`
		Result  struct {
			UID      string `json:"uid"`
			Playback struct {
				HLS string `json:"hls"`
			} `json:"playback"`
			Preview string `json:"preview"`
		} `json:"result"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil || !parsed.Success || parsed.Result.UID == "" {
		return "", "", fmt.Errorf("invalid upload response")
	}

	videoURL := parsed.Result.Playback.HLS
	if videoURL == "" {
		videoURL = parsed.Result.Preview
	}
	return videoURL, parsed.Result.UID, nil
}

func (c *CloudflareVideoStorage) uploadToR2(ctx context.Context, objectKey, contentType string, data []byte) (string, string, error) {
	cleanKey := strings.TrimLeft(objectKey, "/")
	targetURL := fmt.Sprintf("%s/%s/%s", c.Endpoint, url.PathEscape(c.Bucket), encodeS3Path(cleanKey))

	parsedURL, err := url.Parse(targetURL)
	if err != nil {
		return "", "", err
	}

	payloadHash := sha256Hex(data)
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	region := "auto"
	service := "s3"

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, bytes.NewReader(data))
	if err != nil {
		return "", "", err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Host", parsedURL.Host)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	req.Header.Set("x-amz-date", amzDate)

	canonicalHeadersMap := map[string]string{
		"content-type":         contentType,
		"host":                 parsedURL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	headerKeys := make([]string, 0, len(canonicalHeadersMap))
	for k := range canonicalHeadersMap {
		headerKeys = append(headerKeys, k)
	}
	sort.Strings(headerKeys)

	var canonicalHeaders strings.Builder
	for _, k := range headerKeys {
		canonicalHeaders.WriteString(k)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(strings.TrimSpace(canonicalHeadersMap[k]))
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerKeys, ";")

	canonicalRequest := strings.Join([]string{
		http.MethodPut,
		parsedURL.EscapedPath(),
		"",
		canonicalHeaders.String(),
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

	signingKey := deriveSigningKey(c.SecretAccessKey, dateStamp, region, service)
	signature := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))
	authHeader := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.AccessKeyID,
		credentialScope,
		signedHeaders,
		signature,
	)
	req.Header.Set("Authorization", authHeader)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("failed to upload video")
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("video upload failed (%d)", resp.StatusCode)
	}

	publicURL := ""
	if c.PublicVideoBaseURL != "" {
		publicURL = fmt.Sprintf("%s/%s", c.PublicVideoBaseURL, encodeS3Path(cleanKey))
	} else {
		publicURL = targetURL
	}
	return publicURL, cleanKey, nil
}

func encodeS3Path(p string) string {
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func deriveSigningKey(secretKey, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	return hmacSHA256(kService, "aws4_request")
}
