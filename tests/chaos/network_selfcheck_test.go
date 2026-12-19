//go:build chaos

package chaos

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/tests/chaos/composeutil"
)

const (
	defaultCPAPI        = "http://127.0.0.1:18080"
	defaultCPDaprHTTP   = "http://127.0.0.1:13500"
	defaultToxiVGW      = "http://toxiproxy:17070"
	defaultHostVGW      = "http://127.0.0.1:17070"
	defaultLivenessWait = 45 * time.Second
	pollInterval        = 250 * time.Millisecond
)

var (
	stackOnce    sync.Once
	stackBackend composeutil.Backend
	stackDir     string
	stackErr     error
	stackCleanup func()
)

func TestMain(m *testing.M) {
	code := m.Run()
	if stackCleanup != nil {
		stackCleanup()
	}
	os.Exit(code)
}

func envOr(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok && strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

// ensureStack detects the compose backend and brings the topology up exactly
// once for the whole chaos test binary.
func ensureStack(t *testing.T) (composeutil.Backend, string) {
	t.Helper()
	if os.Getenv("SOFA_CHAOS_DISABLE") == "1" {
		t.Skip("SOFA_CHAOS_DISABLE=1")
	}
	stackOnce.Do(upStack)
	if stackErr != nil {
		t.Fatalf("chaos stack: %v", stackErr)
	}
	return stackBackend, stackDir
}

func upStack() {
	stackBackend, stackErr = composeutil.Detect(nil, nil, nil)
	if stackErr != nil {
		return
	}
	stackDir, stackErr = os.Getwd()
	if stackErr != nil {
		return
	}
	composeFile := composeutil.File(stackDir)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if out, err := stackBackend.Up(ctx, composeutil.SystemRunner(), stackDir, composeFile); err != nil {
		stackErr = fmt.Errorf("compose up: %w: %s", err, out)
		return
	}
	stackCleanup = func() {
		downCtx, downCancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer downCancel()
		_, _ = stackBackend.Down(downCtx, composeutil.SystemRunner(), stackDir, composeFile)
	}
	bucketCtx, bucketCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer bucketCancel()
	if err := provisionChaosBucket(bucketCtx); err != nil {
		stackErr = fmt.Errorf("provision chaos bucket: %w", err)
	}
}

// provisionChaosBucket creates the workload object bucket once the stack is up
// so every test can run independently of TestVersityGWPresignedRoundTrip.
func provisionChaosBucket(ctx context.Context) error {
	endpoint := envOr("SOFA_CHAOS_HOST_VGW_ENDPOINT", defaultHostVGW)
	bucket := envOr("SOFA_CHAOS_S3_BUCKET", "sofa-chaos")
	client := newS3Client(endpoint)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
		if err == nil || strings.Contains(err.Error(), "BucketAlreadyOwnedByYou") || strings.Contains(err.Error(), "exists") {
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("create bucket %s at %s: %w (last error: %v)", bucket, endpoint, ctx.Err(), lastErr)
		case <-ticker.C:
		}
	}
}

// TestNetworkBlackholeSelfCheck drives the five disconnect behaviours from the
// design doc §6.2. Assertions ①–④ run against the live registry; ⑤ proves the
// Stage-D four-tuple fence rejects a stale checkpoint on the standalone nib
// work plane.
func TestNetworkBlackholeSelfCheck(t *testing.T) {
	backend, dir := ensureStack(t)
	composeFile := composeutil.File(dir)
	toxi := composeutil.NewToxiproxyClient(envOr("SOFA_CHAOS_TOXIPROXY_API", composeutil.DefaultToxiproxyAPI))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := toxi.WaitReady(ctx); err != nil {
		t.Fatalf("toxiproxy ready: %v", err)
	}
	cpAPI := envOr("SOFA_CHAOS_CP_API", defaultCPAPI)
	waitForWorker(t, ctx, cpAPI, "worker-1", "HEALTHY")
	// Worker heartbeats leave worker-1 through the shared control-plane Dapr
	// ingress proxy (toxiproxy has no per-source filtering), while reverse
	// pings and registry probes enter worker-1 through toxi_w1_dapr. Disabling
	// both cuts the worker's Dapr plane in both directions.
	for _, proxy := range []string{"toxi_cp_dapr", "toxi_w1_dapr"} {
		if err := toxi.SetEnabled(ctx, proxy, false); err != nil {
			t.Fatalf("blackhole %s: %v", proxy, err)
		}
	}
	t.Run("01_heartbeat_stops", func(t *testing.T) { assertHeartbeatStops(t, cpAPI) })
	t.Run("02_reverse_ping_fails", func(t *testing.T) { assertReversePingFails(t, ctx) })
	t.Run("03_worker_process_stays_alive", func(t *testing.T) { assertWorkerComputes(t, backend, dir, composeFile) })
	t.Run("04_registry_marks_dead", func(t *testing.T) { assertRegistryDead(t, cpAPI) })
	if err := toxi.Reset(ctx); err != nil {
		t.Fatalf("restore network: %v", err)
	}
	t.Run("05_stale_checkpoint_rejected", func(t *testing.T) {
		assertStaleCheckpointRejected(t)
	})
}

// assertStaleCheckpointRejected proves a stale (Generation, Attempt, LeaseID)
// checkpoint against the nib TaskActor is rejected and cannot advance the task's
// checkpoint sequence or settle it.
func assertStaleCheckpointRejected(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)
	requireChaosTaskActorStack(t, ctx)

	owner := newChaosTaskOwner(newChaosKey("run-net-stale"), 1)
	req := mustSubmitChaosTask(t, ctx, owner, 1, 60, 500)
	taskID := req.Spec.TaskID
	registerChaosTaskCleanup(t, taskID, 1)

	running := waitChaosTaskStatus(t, ctx, taskID, model.TaskStatusRunning)
	if running.LeaseID == "" {
		t.Fatalf("running snapshot lacks lease identity: %+v", running)
	}
	staleAttempt := uint64(0)
	if running.Attempt > 0 {
		staleAttempt = running.Attempt - 1
	}
	status, body, err := reportChaosCheckpoint(ctx, taskID, running.Generation, staleAttempt, "stale-"+running.LeaseID, 9001)
	if err != nil {
		t.Fatalf("stale checkpoint request: %v", err)
	}
	requireRejectedCheckpoint(t, taskID, status, body)
	after, err := chaosTaskSnapshot(ctx, taskID)
	if err != nil {
		t.Fatalf("snapshot after stale checkpoint: %v", err)
	}
	if after.CheckpointSeq >= 9001 {
		t.Fatalf("stale checkpoint advanced checkpoint_seq to %d", after.CheckpointSeq)
	}
	if after.Status == model.TaskStatusSucceeded {
		t.Fatalf("stale checkpoint settled the task: %+v", after)
	}
}

// assertHeartbeatStops proves worker-authored heartbeat freshness stops being
// refreshed. The registry projects heartbeat freshness through the process
// status (LastHeartbeatAt is internal), so leaving HEALTHY and staying out is
// the observable witness that no fresh heartbeat is arriving.
func assertHeartbeatStops(t *testing.T, cpAPI string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), defaultLivenessWait)
	defer cancel()
	if err := waitForWorkerStatus(ctx, cpAPI, "worker-1", func(status string) bool {
		return status == "SUSPECT" || status == "DEAD"
	}); err != nil {
		t.Fatalf("worker-1 kept a fresh heartbeat while blackholed: %v", err)
	}
}

func assertReversePingFails(t *testing.T, ctx context.Context) {
	t.Helper()
	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := invokeWorkerPing(pingCtx, envOr("SOFA_CHAOS_CP_DAPR_HTTP", defaultCPDaprHTTP), "worker-1"); err == nil {
		t.Fatal("reverse InvokeMethod(ping) succeeded through the blackholed toxi_w1_dapr proxy")
	}
}

func assertWorkerComputes(t *testing.T, backend composeutil.Backend, dir, composeFile string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	script := "kill -0 1 && i=0; while [ $i -lt 200000 ]; do i=$((i+1)); done; echo compute-alive:$i"
	out, err := backend.Exec(ctx, composeutil.SystemRunner(), dir, composeFile, "worker-1", "sh", "-c", script)
	if err != nil {
		t.Fatalf("worker-1 stopped computing: %v: %s", err, out)
	}
	if !strings.Contains(string(out), "compute-alive:200000") {
		t.Fatalf("worker-1 compute proof missing: %s", out)
	}
}

func assertRegistryDead(t *testing.T, cpAPI string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), defaultLivenessWait*2)
	defer cancel()
	if err := waitForWorkerStatus(ctx, cpAPI, "worker-1", func(status string) bool { return status == "DEAD" }); err != nil {
		t.Fatalf("registry never marked worker-1 DEAD: %v", err)
	}
}

// TestVersityGWPresignedRoundTrip validates that the control-plane signing
// endpoint (http://toxiproxy:17070) is byte-identical to the zero-credential
// worker access address, and that Sofa metadata plus multipart ETags survive.
func TestVersityGWPresignedRoundTrip(t *testing.T) {
	_, _ = ensureStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	bucket := envOr("SOFA_CHAOS_S3_BUCKET", "sofa-chaos")
	toxiEndpoint := envOr("SOFA_CHAOS_TOXI_VGW_ENDPOINT", defaultToxiVGW)
	hostEndpoint := envOr("SOFA_CHAOS_HOST_VGW_ENDPOINT", defaultHostVGW)
	key := fmt.Sprintf("chaos/slice194/%d.bin", time.Now().UnixNano())
	body := []byte("stage13-slice194-presigned-roundtrip")
	ensureBucket(ctx, t, newS3Client(hostEndpoint), bucket)
	runPresignedPutHeadGet(t, ctx, newS3Client(toxiEndpoint), hostEndpoint, bucket, key, body)
	runMultipartETag(t, ctx, hostEndpoint, bucket, key+".multipart")
}

func newS3Client(endpoint string) *s3.Client {
	return s3.New(s3.Options{
		Region:       envOr("SOFA_CHAOS_S3_REGION", "us-east-1"),
		Credentials:  credentials.NewStaticCredentialsProvider(envOr("SOFA_CHAOS_S3_ACCESS_KEY", "chaos-access"), envOr("SOFA_CHAOS_S3_SECRET_KEY", "chaos-secret"), ""),
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
	})
}

func ensureBucket(ctx context.Context, t *testing.T, client *s3.Client, bucket string) {
	t.Helper()
	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	if err != nil && !strings.Contains(err.Error(), "BucketAlreadyOwnedByYou") && !strings.Contains(err.Error(), "exists") {
		t.Fatalf("create bucket %s: %v", bucket, err)
	}
}

func runPresignedPutHeadGet(t *testing.T, ctx context.Context, client *s3.Client, hostEndpoint, bucket, key string, body []byte) {
	t.Helper()
	presign := s3.NewPresignClient(client)
	sum := hex.EncodeToString(sha256Sum(body))
	size := strconv.Itoa(len(body))
	put, err := presign.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(body),
		ContentLength: aws.Int64(int64(len(body))),
		Metadata:      map[string]string{"sofa-sha256": sum, "sofa-size": size},
	}, presignExpiry)
	if err != nil {
		t.Fatalf("presign put: %v", err)
	}
	assertSigningHost(t, put.URL, "toxiproxy:17070")
	if status, _, _, err := executePresigned(ctx, put, hostEndpoint, body); err != nil || status >= http.StatusMultipleChoices {
		t.Fatalf("presigned PUT status=%d err=%v", status, err)
	}
	head, err := presign.PresignHeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}, presignExpiry)
	if err != nil {
		t.Fatalf("presign head: %v", err)
	}
	status, headers, _, err := executePresigned(ctx, head, hostEndpoint, nil)
	assertSofaMetadata(t, status, headers, err, sum, size)
	get, err := presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}, presignExpiry)
	if err != nil {
		t.Fatalf("presign get: %v", err)
	}
	status, _, got, err := executePresigned(ctx, get, hostEndpoint, nil)
	if err != nil || status != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("presigned GET status=%d body match=%v err=%v", status, bytes.Equal(got, body), err)
	}
}

func assertSofaMetadata(t *testing.T, status int, headers http.Header, err error, wantSHA, wantSize string) {
	t.Helper()
	if err != nil || status != http.StatusOK {
		t.Fatalf("presigned HEAD status=%d err=%v", status, err)
	}
	if got := headers.Get("X-Amz-Meta-Sofa-Sha256"); got != wantSHA {
		t.Fatalf("X-Amz-Meta-Sofa-Sha256 = %q, want %q", got, wantSHA)
	}
	if got := headers.Get("X-Amz-Meta-Sofa-Size"); got != wantSize {
		t.Fatalf("X-Amz-Meta-Sofa-Size = %q, want %q", got, wantSize)
	}
}

func runMultipartETag(t *testing.T, ctx context.Context, hostEndpoint, bucket, key string) {
	t.Helper()
	client := newS3Client(hostEndpoint)
	part := bytes.Repeat([]byte("sofa-chaos-part-"), 1<<19) // 8 MiB, above the 5 MiB minimum
	create, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		t.Fatalf("create multipart: %v", err)
	}
	upload, err := client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(bucket), Key: aws.String(key), UploadId: create.UploadId,
		PartNumber: aws.Int32(1), Body: bytes.NewReader(part), ContentLength: aws.Int64(int64(len(part))),
	})
	if err != nil {
		t.Fatalf("upload part: %v", err)
	}
	complete, err := client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(bucket), Key: aws.String(key), UploadId: create.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{ETag: upload.ETag, PartNumber: aws.Int32(1)}}},
	})
	if err != nil {
		t.Fatalf("complete multipart: %v", err)
	}
	if etag := aws.ToString(complete.ETag); !strings.Contains(etag, "-") {
		t.Fatalf("multipart ETag %q missing the -<parts> suffix", etag)
	}
}

func presignExpiry(opts *s3.PresignOptions) { opts.Expires = 15 * time.Minute }

func sha256Sum(body []byte) []byte {
	sum := sha256.Sum256(body)
	return sum[:]
}

func assertSigningHost(t *testing.T, rawURL, wantHost string) {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse presigned url: %v", err)
	}
	if parsed.Host != wantHost {
		t.Fatalf("presigned URL host = %q, want %q so SigV4 Host matches the worker access address", parsed.Host, wantHost)
	}
}

// executePresigned dials hostEndpoint while preserving the signed Host header,
// exactly like a worker that resolves the presign hostname to the gateway.
func executePresigned(ctx context.Context, presigned *v4.PresignedHTTPRequest, hostEndpoint string, body []byte) (int, http.Header, []byte, error) {
	parsed, err := url.Parse(presigned.URL)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("parse presigned url: %w", err)
	}
	signedHost := parsed.Host
	gateway, err := url.Parse(hostEndpoint)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("parse gateway endpoint: %w", err)
	}
	parsed.Scheme = gateway.Scheme
	parsed.Host = gateway.Host
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, presigned.Method, parsed.String(), reader)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("build presigned request: %w", err)
	}
	for key, values := range presigned.SignedHeader {
		if strings.EqualFold(key, "Host") || strings.EqualFold(key, "Content-Length") {
			continue
		}
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	req.Host = signedHost
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("execute presigned request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, fmt.Errorf("read presigned response: %w", err)
	}
	return resp.StatusCode, resp.Header, data, nil
}

func invokeWorkerPing(ctx context.Context, daprHTTP, appID string) error {
	endpoint := strings.TrimRight(daprHTTP, "/") + "/v1.0/invoke/" + url.PathEscape(appID) + "/method/ping"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("ping status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

type workersResponse struct {
	Workers []struct {
		ProcessID string `json:"process_id"`
		AppID     string `json:"app_id"`
		Status    string `json:"status"`
	} `json:"workers"`
}

func fetchWorkerStatus(ctx context.Context, cpAPI, workerID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(cpAPI, "/")+"/api/v1/workers?include_dead=true", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+envOr("SOFA_CHAOS_API_TOKEN", "chaos-api-token"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("workers API status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var payload workersResponse
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", fmt.Errorf("decode workers API: %w", err)
	}
	for _, worker := range payload.Workers {
		if worker.ProcessID == workerID || worker.AppID == workerID {
			return worker.Status, nil
		}
	}
	return "", fmt.Errorf("worker %q not registered", workerID)
}

func waitForWorkerStatus(ctx context.Context, cpAPI, workerID string, accept func(string) bool) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	last := "unknown"
	for {
		status, err := fetchWorkerStatus(ctx, cpAPI, workerID)
		if err == nil {
			last = status
			if accept(status) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("last status %q: %w", last, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitForWorker(t *testing.T, ctx context.Context, cpAPI, workerID, status string) {
	t.Helper()
	if err := waitForWorkerStatus(ctx, cpAPI, workerID, func(got string) bool { return got == status }); err != nil {
		t.Fatalf("worker %s never reached %s: %v", workerID, status, err)
	}
}
