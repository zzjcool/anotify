package capability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/backoff"
	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

// testArtifact 造一份最小可用产物，返回归一化对象、digest 与可下发的 YAML 字节。
func testArtifact(t *testing.T, name string, version int, commands []string) (*artifact.Artifact, string, []byte) {
	t.Helper()
	a := &artifact.Artifact{
		APIVersion: artifact.APIVersion,
		Kind:       artifact.KindCapability,
		Metadata:   artifact.Metadata{Name: name, Version: version},
		Spec: artifact.Spec{
			Params: json.RawMessage(`{}`),
			Next:   []string{},
			Run: artifact.Run{
				Entrypoint: "run.sh",
				Files:      map[string]string{"run.sh": "#!/bin/sh\necho ok\n"},
			},
			Requires: artifact.Requires{Commands: commands, Values: []string{}},
		},
	}
	data, err := artifact.MarshalYAML(a)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	parsed, digest, err := artifact.Decode(data)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	return parsed, digest, data
}

func refFor(digest string) protocol.DeployRefs {
	return protocol.DeployRefs{Namespace: "default", Name: "greeter", Version: 3, Digest: digest}
}

func TestFetchSuccess(t *testing.T) {
	_, digest, data := testArtifact(t, "greeter", 3, []string{"sh"})
	var requests int32
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		gotPath = r.URL.Path
		gotAuth = r.Header.Get(protocol.EmitAuthHeader)
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(data)
	}))
	defer srv.Close()

	fetcher, err := NewFetcher("ws"+strings.TrimPrefix(srv.URL, "http"), "node-token")
	if err != nil {
		t.Fatal(err)
	}
	fetcher.AllowNamespace = func(ns string) bool { return ns == "default" }
	a, gotDigest, err := fetcher.Fetch(context.Background(), refFor(digest))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if gotDigest != digest || a.Metadata.Name != "greeter" || a.Metadata.Version != 3 {
		t.Fatalf("产物 = %+v, digest = %s", a.Metadata, gotDigest)
	}
	if gotPath != ArtifactPathPrefix+digest {
		t.Fatalf("GET path = %q", gotPath)
	}
	if gotAuth != "Bearer node-token" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if requests != 1 {
		t.Fatalf("请求次数 = %d", requests)
	}
}

func TestFetchRejectsAllCredentialRedirects(t *testing.T) {
	_, digest, data := testArtifact(t, "greeter", 3, nil)
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, route := range []string{"same_origin", "different_port", "different_host", "tls_to_http"} {
			for _, policy := range []string{"default", "permissive"} {
				t.Run(fmt.Sprintf("%d/%s/%s", status, route, policy), func(t *testing.T) {
					var firstRequests, secondRequests, redirectCalls atomic.Int32
					var credentialsOK atomic.Bool
					secondHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						secondRequests.Add(1)
						_, _ = w.Write(data)
					})
					second := httptest.NewServer(secondHandler)
					t.Cleanup(second.Close)
					target := second.URL + "/redirected"
					if route == "different_host" {
						target = strings.Replace(target, "127.0.0.1", "localhost", 1)
					} else if route == "same_origin" {
						target = "/redirected"
					}
					firstHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/redirected" {
							secondHandler.ServeHTTP(w, r)
							return
						}
						firstRequests.Add(1)
						credentialsOK.Store(r.Method == http.MethodGet && r.Header.Get(protocol.EmitAuthHeader) == "Bearer private-node-token")
						w.Header().Set("Location", target)
						w.WriteHeader(status)
						_, _ = io.WriteString(w, "<html>raw-fetch-body-marker private-node-token</html>")
					})
					var first *httptest.Server
					if route == "tls_to_http" {
						first = httptest.NewTLSServer(firstHandler)
					} else {
						first = httptest.NewServer(firstHandler)
					}
					t.Cleanup(first.Close)
					caller := first.Client()
					caller.Timeout = 3 * time.Second
					caller.Jar, _ = cookiejar.New(nil)
					if policy == "permissive" {
						caller.CheckRedirect = func(*http.Request, []*http.Request) error { redirectCalls.Add(1); return nil }
					}
					original := *caller
					fetcher, err := NewFetcher(first.URL, "private-node-token")
					if err != nil {
						t.Fatal(err)
					}
					fetcher.SetHTTPClient(caller)
					_, _, err = fetcher.Fetch(context.Background(), refFor(digest))
					var fetchErr *Error
					if !errors.As(err, &fetchErr) || fetchErr.Status != status || fetchErr.Code != CodeBadStatus {
						t.Errorf("redirect must fail with original HTTP %d, got %v", status, err)
					}
					if secondRequests.Load() != 0 {
						t.Errorf("Location target received %d requests; must be zero", secondRequests.Load())
					}
					if firstRequests.Load() != 1 || !credentialsOK.Load() || redirectCalls.Load() != 0 {
						t.Error("initial credential GET or enforced redirect policy violated")
					}
					if fetcher.http != caller || caller.Transport != original.Transport || caller.Timeout != original.Timeout || caller.Jar != original.Jar || reflect.ValueOf(caller.CheckRedirect).Pointer() != reflect.ValueOf(original.CheckRedirect).Pointer() {
						t.Error("injected client settings were mutated")
					}
					assertFetchErrorSafe(t, err, "private-node-token", "raw-fetch-body-marker", "<html>")
				})
			}
		}
	}
}

func assertFetchErrorSafe(t *testing.T, err error, forbidden ...string) {
	t.Helper()
	var fetchErr *Error
	if !errors.As(err, &fetchErr) {
		t.Fatalf("expected fetch failure, got %v", err)
	}
	encoded, marshalErr := json.Marshal(fetchErr)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	for _, text := range []string{err.Error(), fmt.Sprint(err), fmt.Errorf("deploy HTTP failure: %w", err).Error(), fmt.Sprintf("%#v", fetchErr), string(encoded)} {
		for _, secret := range forbidden {
			if strings.Contains(text, secret) {
				t.Errorf("HTTP error exposed untrusted response value %q", secret)
				return
			}
		}
	}
}

func TestFetchMalformedLocationDoesNotEchoCredentials(t *testing.T) {
	_, digest, _ := testArtifact(t, "greeter", 3, nil)
	for _, policy := range []string{"default", "permissive"} {
		t.Run(policy, func(t *testing.T) {
			var targetRequests, redirectCalls atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetRequests.Add(1) }))
			defer target.Close()
			var credentialsOK atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				credentialsOK.Store(r.Header.Get(protocol.EmitAuthHeader) == "Bearer private-node-token")
				w.Header().Set("Location", target.URL+"/private-node-token/%zz")
				w.WriteHeader(http.StatusFound)
				_, _ = io.WriteString(w, "<html>raw-fetch-body-marker</html>")
			}))
			defer srv.Close()
			caller := srv.Client()
			if policy == "permissive" {
				caller.CheckRedirect = func(*http.Request, []*http.Request) error { redirectCalls.Add(1); return nil }
			}
			original := *caller
			fetcher, err := NewFetcher(srv.URL, "private-node-token")
			if err != nil {
				t.Fatal(err)
			}
			fetcher.SetHTTPClient(caller)
			a, gotDigest, err := fetcher.Fetch(context.Background(), refFor(digest))
			if a != nil || gotDigest != "" || !IsCode(err, CodeNetwork) || !credentialsOK.Load() || targetRequests.Load() != 0 || redirectCalls.Load() != 0 {
				t.Fatalf("malformed Location must fail without forwarding: %v", err)
			}
			if caller.Transport != original.Transport || caller.Timeout != original.Timeout || caller.Jar != original.Jar || reflect.ValueOf(caller.CheckRedirect).Pointer() != reflect.ValueOf(original.CheckRedirect).Pointer() {
				t.Error("injected client settings were mutated")
			}
			assertFetchErrorSafe(t, err, "private-node-token", "raw-fetch-body-marker", "%zz")
		})
	}
}

func TestFetchTransportFailureClassification(t *testing.T) {
	_, digest, _ := testArtifact(t, "greeter", 3, nil)
	for _, kind := range []string{"timeout", "canceled", "failed"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if kind == "canceled" {
					cancel()
				}
				<-release
			}))
			defer srv.Close()
			defer close(release)
			if kind == "failed" {
				srv.Close()
			}
			caller := srv.Client()
			caller.Timeout = 25 * time.Millisecond
			fetcher, err := NewFetcher(srv.URL, "private-node-token")
			if err != nil {
				t.Fatal(err)
			}
			fetcher.SetHTTPClient(caller)
			a, gotDigest, err := fetcher.Fetch(ctx, refFor(digest))
			var fetchErr *Error
			if a != nil || gotDigest != "" || !errors.As(err, &fetchErr) || fetchErr.Code != CodeNetwork || fetchErr.Status != 0 || !strings.Contains(strings.ToLower(fetchErr.Message), kind) {
				t.Fatalf("expected classified %s network failure, got %v", kind, err)
			}
			assertFetchErrorSafe(t, err, "private-node-token")
		})
	}
}

func TestFetchStatusErrors(t *testing.T) {
	_, digest, _ := testArtifact(t, "greeter", 3, nil)
	cases := []struct {
		status int
		code   string
	}{
		{http.StatusBadRequest, CodeBadRef},
		{http.StatusUnauthorized, CodeUnauthorized},
		{http.StatusForbidden, CodeForbidden},
		{http.StatusNotFound, CodeNotFound},
		{http.StatusInternalServerError, CodeBadStatus},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d", tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "<html>raw-fetch-body-marker private-node-token</html>", tc.status)
			}))
			defer srv.Close()
			fetcher, err := NewFetcher("ws"+strings.TrimPrefix(srv.URL, "http"), "private-node-token")
			if err != nil {
				t.Fatal(err)
			}
			fetcher.Policy.Backoff = backoff.Options{Base: time.Millisecond, Max: 4 * time.Millisecond}
			_, _, err = fetcher.Fetch(context.Background(), refFor(digest))
			if err == nil || !IsCode(err, tc.code) {
				t.Fatalf("err = %v, want code %s", err, tc.code)
			}
			var fetchErr *Error
			if !errors.As(err, &fetchErr) || fetchErr.Status != tc.status {
				t.Fatalf("status = %+v", err)
			}
			assertFetchErrorSafe(t, err, "private-node-token", "raw-fetch-body-marker", "<html>")
		})
	}
}

func TestFetchRetriesTransientGateways(t *testing.T) {
	want, digest, data := testArtifact(t, "greeter", 3, []string{"sh"})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1:
			http.Error(w, "bad gateway", http.StatusBadGateway)
		case 2:
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		default:
			_, _ = w.Write(data)
		}
	}))
	defer srv.Close()
	fetcher, err := NewFetcher("ws"+strings.TrimPrefix(srv.URL, "http"), "private-node-token")
	if err != nil {
		t.Fatal(err)
	}
	fetcher.Policy.Backoff = backoff.Options{Base: time.Millisecond, Max: 4 * time.Millisecond}
	got, gotDigest, err := fetcher.Fetch(context.Background(), refFor(digest))
	if err != nil || gotDigest != digest || got == nil || got.Metadata.Version != want.Metadata.Version {
		t.Fatalf("502/503 后重试应成功：digest=%s err=%v", gotDigest, err)
	}
	if hits.Load() != 3 {
		t.Fatalf("请求次数 = %d，期望 3（502 → 503 → 200）", hits.Load())
	}
}

func TestFetchDigestMismatch(t *testing.T) {
	_, digest, _ := testArtifact(t, "greeter", 3, nil)
	_, otherDigest, otherData := testArtifact(t, "greeter", 3, []string{"other"})
	if otherDigest == digest {
		t.Fatal("测试产物 digest 不应相同")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(otherData)
	}))
	defer srv.Close()
	fetcher, _ := NewFetcher("ws"+strings.TrimPrefix(srv.URL, "http"), "tok")
	// 用真实 digest 当请求，但服务端回另一份内容。
	_, _, err := fetcher.Fetch(context.Background(), refFor(digest))
	if err == nil || !IsCode(err, CodeDigestMismatch) {
		t.Fatalf("err = %v, want digest_mismatch", err)
	}
}

func TestFetchRefMismatch(t *testing.T) {
	_, digest, data := testArtifact(t, "greeter", 3, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	fetcher, _ := NewFetcher("ws"+strings.TrimPrefix(srv.URL, "http"), "tok")
	ref := refFor(digest)
	ref.Name = "other"
	_, _, err := fetcher.Fetch(context.Background(), ref)
	if err == nil || !IsCode(err, CodeRefMismatch) {
		t.Fatalf("err = %v, want ref_mismatch", err)
	}
	ref = refFor(digest)
	ref.Version = 9
	_, _, err = fetcher.Fetch(context.Background(), ref)
	if err == nil || !IsCode(err, CodeRefMismatch) {
		t.Fatalf("version 不符 err = %v, want ref_mismatch", err)
	}
}

func TestFetchInvalidSpec(t *testing.T) {
	_, digest, _ := testArtifact(t, "greeter", 3, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "apiVersion: anotify/v1\nkind: Capability\nmetadata: {name: greeter, version: 3}\nspec:\n  run: {entrypoint: nope}\n")
	}))
	defer srv.Close()
	fetcher, _ := NewFetcher("ws"+strings.TrimPrefix(srv.URL, "http"), "tok")
	_, _, err := fetcher.Fetch(context.Background(), refFor(digest))
	if err == nil || !IsCode(err, CodeBadArtifact) {
		t.Fatalf("err = %v, want bad_artifact", err)
	}
}

func TestFetchNamespaceDeniedNoRequest(t *testing.T) {
	_, digest, _ := testArtifact(t, "greeter", 3, nil)
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
	}))
	defer srv.Close()
	fetcher, _ := NewFetcher("ws"+strings.TrimPrefix(srv.URL, "http"), "tok")
	fetcher.AllowNamespace = func(ns string) bool { return ns == "team-a" }
	_, _, err := fetcher.Fetch(context.Background(), refFor(digest))
	if err == nil || !IsCode(err, CodeNamespaceDeny) {
		t.Fatalf("err = %v, want namespace_denied", err)
	}
	if requests != 0 {
		t.Fatalf("未授权 ns 不应发 GET，实际 %d 次", requests)
	}
}

func TestFetchBadRef(t *testing.T) {
	fetcher, _ := NewFetcher("ws://127.0.0.1:1", "tok")
	for _, ref := range []protocol.DeployRefs{
		{Namespace: "default", Name: "greeter", Version: 1, Digest: "sha256:bad"},
		{Namespace: "default", Name: "Greeter", Version: 1, Digest: "sha256:" + strings.Repeat("a", 64)},
		{Namespace: "default", Name: "greeter", Version: 0, Digest: "sha256:" + strings.Repeat("a", 64)},
		{Namespace: "Bad", Name: "greeter", Version: 1, Digest: "sha256:" + strings.Repeat("a", 64)},
	} {
		if _, _, err := fetcher.Fetch(context.Background(), ref); err == nil || !IsCode(err, CodeBadRef) {
			t.Fatalf("ref %+v err = %v, want bad_ref", ref, err)
		}
	}
}

func TestCacheStoreLoadRoundTrip(t *testing.T) {
	root := t.TempDir()
	cache := NewCache(filepath.Join(root, "capabilities"))
	a, digest, _ := testArtifact(t, "greeter", 3, []string{"sh"})
	entry, err := cache.Store(a, digest)
	if err != nil {
		t.Fatalf("Store: %v", err)
	}
	info, err := os.Stat(entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("缓存文件权限 = %o, want 600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(entry.Path))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("条目目录权限 = %o, want 700", dirInfo.Mode().Perm())
	}
	loaded, err := cache.Load(digest)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Digest != digest || loaded.Name != "greeter" || loaded.Version != 3 {
		t.Fatalf("loaded = %+v", loaded)
	}
	entries, problems := cache.Entries()
	if len(problems) != 0 || len(entries) != 1 || entries[0].Digest != digest {
		t.Fatalf("Entries = %+v problems=%v", entries, problems)
	}
}

func TestCacheStoreRejectsLegacyBadParamSchema(t *testing.T) {
	a, _, _ := testArtifact(t, "legacy-bad-params", 1, nil)
	a.Spec.Params = json.RawMessage(`{"type":"array","items":{"type":"string"}}`)
	badDigest, err := artifact.Digest(a) // 身份先算对：拒绝必须来自 Validate，不是 digest 不匹配
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	cache := NewCache(t.TempDir())
	if _, err := cache.Store(a, badDigest); err == nil {
		t.Fatal("坏 params 产物必须被节点缓存拒绝（deploy ack = Failed）")
	} else if !strings.Contains(err.Error(), artifact.CodeParamSchemaInvalid) ||
		!strings.Contains(err.Error(), "schema.type 必须是 object") {
		t.Fatalf("错误应带 param_schema 与原因，得到 %v", err)
	}
	if entries, _ := cache.Entries(); len(entries) != 0 {
		t.Fatalf("被拒绝的产物不得落盘：%+v", entries)
	}
}

func TestCacheStoreRejectsDigestMismatch(t *testing.T) {
	cache := NewCache(t.TempDir())
	a, _, _ := testArtifact(t, "greeter", 3, nil)
	other := "sha256:" + strings.Repeat("b", 64)
	if _, err := cache.Store(a, other); err == nil {
		t.Fatal("digest 不一致应拒绝")
	}
}

func TestCacheRejectsCorruptContent(t *testing.T) {
	root := t.TempDir()
	cache := NewCache(root)
	a, digest, _ := testArtifact(t, "greeter", 3, nil)
	if _, err := cache.Store(a, digest); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, strings.TrimPrefix(digest, "sha256:"), artifactFileName)
	if err := os.WriteFile(target, []byte("this is not an artifact"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Load(digest); err == nil {
		t.Fatal("损坏缓存应拒绝读取")
	}
	entries, problems := cache.Entries()
	if len(entries) != 0 || len(problems) != 1 {
		t.Fatalf("Entries = %+v, problems = %v", entries, problems)
	}
}

func TestCacheRejectsSymlinkEntryDir(t *testing.T) {
	root := t.TempDir()
	cache := NewCache(root)
	a, digest, _ := testArtifact(t, "greeter", 3, nil)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, strings.TrimPrefix(digest, "sha256:"))); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Load(digest); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("符号链接条目应拒绝: %v", err)
	}
	if _, err := cache.Store(a, digest); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("符号链接条目不应可写: %v", err)
	}
}

func TestCacheRejectsSymlinkFile(t *testing.T) {
	root := t.TempDir()
	cache := NewCache(root)
	_, digest, data := testArtifact(t, "greeter", 3, nil)
	outside := filepath.Join(t.TempDir(), "artifact.yaml")
	if err := os.WriteFile(outside, data, 0o600); err != nil {
		t.Fatal(err)
	}
	entryDir := filepath.Join(root, strings.TrimPrefix(digest, "sha256:"))
	if err := os.MkdirAll(entryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(entryDir, artifactFileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Load(digest); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("符号链接文件应拒绝: %v", err)
	}
}

func TestCacheEntriesKeepsGoodSkipsCorrupt(t *testing.T) {
	root := t.TempDir()
	cache := NewCache(root)
	good, digest, _ := testArtifact(t, "greeter", 3, nil)
	if _, err := cache.Store(good, digest); err != nil {
		t.Fatal(err)
	}
	badDir := filepath.Join(root, strings.Repeat("c", 64))
	if err := os.MkdirAll(badDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, artifactFileName), []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, problems := cache.Entries()
	if len(entries) != 1 || entries[0].Digest != digest {
		t.Fatalf("好条目应保留: %+v", entries)
	}
	if len(problems) != 1 {
		t.Fatalf("坏条目应进 error 列表: %v", problems)
	}
}

func newDeployFixture(t *testing.T, status int) (*Deployer, *Cache, protocol.CapabilityDeployFrame, string, int32) {
	t.Helper()
	a, digest, data := testArtifact(t, "greeter", 3, []string{"sh"})
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		if r.Header.Get(protocol.EmitAuthHeader) != "Bearer node-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if status != http.StatusOK {
			http.Error(w, "denied", status)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	fetcher, err := NewFetcher("ws"+strings.TrimPrefix(srv.URL, "http"), "node-token")
	if err != nil {
		t.Fatal(err)
	}
	fetcher.AllowNamespace = func(ns string) bool { return ns == "default" }
	cache := NewCache(t.TempDir())
	frame := protocol.CapabilityDeployFrame{
		Type:       protocol.FrameCapabilityDeploy,
		RequestID:  "req-1",
		DeployRefs: protocol.DeployRefs{Namespace: "default", Name: a.Metadata.Name, Version: a.Metadata.Version, Digest: digest},
	}
	return &Deployer{Fetcher: fetcher, Cache: cache}, cache, frame, digest, requests
}

// TestDeployAckCarriesCommandProbe 回执带上 requires.commands 的探测结果。
//
// 中枢据此更新节点申报（NodesAvailable 的 CommandMissing 判据）：部署刚落地时节点不会
// 重连，不随回执带回去，中枢会一直以为这台机器没有命令 —— 能力部署成功却不可派发。
func TestDeployAckCarriesCommandProbe(t *testing.T) {
	deployer, _, frame, _, _ := newDeployFixture(t, http.StatusOK)
	probed := []string{}
	deployer.LookPath = func(name string) (string, error) {
		probed = append(probed, name)
		if name == "sh" {
			return "/bin/sh", nil
		}
		return "", errors.New("not found")
	}
	ack := deployer.Handle(context.Background(), &frame)
	if ack.Status != protocol.DeployStatusApplied {
		t.Fatalf("ack = %+v", ack)
	}
	if len(probed) == 0 {
		t.Fatal("应为 requires.commands 逐个探测（LookPath 一次都没被调用）")
	}
	if len(ack.Commands) != len(probed) {
		t.Fatalf("回执 commands = %+v，期望与探测项一一对应（%v）", ack.Commands, probed)
	}
	for _, cmd := range ack.Commands {
		if cmd.Name == "sh" {
			if !cmd.Found || cmd.Path == "" {
				t.Fatalf("sh 应 found=true 且带 path，实际 %+v", cmd)
			}
			continue
		}
		if cmd.Found {
			t.Fatalf("没找到的命令必须 found=false：%+v", cmd)
		}
	}
}

func TestDeploySuccessCachesAndAcks(t *testing.T) {
	deployer, cache, frame, digest, _ := newDeployFixture(t, http.StatusOK)
	ack := deployer.Handle(context.Background(), &frame)
	if ack == nil || ack.Status != protocol.DeployStatusApplied {
		t.Fatalf("ack = %+v", ack)
	}
	if ack.RequestID != frame.RequestID || ack.DeployRefs != frame.DeployRefs {
		t.Fatalf("回执 refs 必须与请求一致: %+v vs %+v", ack.DeployRefs, frame.DeployRefs)
	}
	if ack.Error != "" {
		t.Fatalf("成功回执不应有 error: %q", ack.Error)
	}
	if !cache.Has(digest) {
		t.Fatal("成功后必须已缓存")
	}
}

func TestDeployFailureAckSameRefs(t *testing.T) {
	deployer, cache, frame, digest, _ := newDeployFixture(t, http.StatusForbidden)
	ack := deployer.Handle(context.Background(), &frame)
	if ack == nil || ack.Status != protocol.DeployStatusFailed {
		t.Fatalf("ack = %+v", ack)
	}
	if ack.RequestID != frame.RequestID || ack.DeployRefs != frame.DeployRefs {
		t.Fatalf("失败回执也必须带同一组 refs: %+v", ack)
	}
	if !strings.Contains(ack.Error, "forbidden") {
		t.Fatalf("失败原因 = %q", ack.Error)
	}
	if cache.Has(digest) {
		t.Fatal("失败不应缓存")
	}
}

// TestDeployUnknownFieldAckPinsWireReason 钉住未知字段拒收的回执原话：中枢靠这段文本
// 归一 node_too_old（internal/server/resource_capability.go 的 nodeStateReason，#722）。
func TestDeployUnknownFieldAckPinsWireReason(t *testing.T) {
	body := []byte("apiVersion: anotify/v1\nkind: capability\nmetadata:\n  name: greeter\n  version: 3\nspec:\n  bogusTop: 1\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	fetcher, err := NewFetcher("ws"+strings.TrimPrefix(srv.URL, "http"), "node-token")
	if err != nil {
		t.Fatal(err)
	}
	deployer := &Deployer{Fetcher: fetcher, Cache: NewCache(t.TempDir())}
	ack := deployer.Handle(context.Background(), &protocol.CapabilityDeployFrame{
		Type:      protocol.FrameCapabilityDeploy,
		RequestID: "req-1",
		DeployRefs: protocol.DeployRefs{
			Namespace: "default", Name: "greeter", Version: 3,
			Digest: "sha256:" + strings.Repeat("a", 64),
		},
	})
	if ack.Status != protocol.DeployStatusFailed {
		t.Fatalf("未知字段包体必须回 failed（不能静默）: %+v", ack)
	}
	if !strings.HasPrefix(ack.Error, "bad_artifact（HTTP 200）：unknown_field:") {
		t.Fatalf("回执原因 = %q，中枢按 unknown_field 归一 node_too_old，形状不能变", ack.Error)
	}
}

func TestDeployUnauthorizedNamespaceNoGet(t *testing.T) {
	deployer, _, frame, _, requests := newDeployFixture(t, http.StatusOK)
	frame.Namespace = "team-b"
	ack := deployer.Handle(context.Background(), &frame)
	if ack.Status != protocol.DeployStatusFailed || !strings.Contains(ack.Error, "namespace_denied") {
		t.Fatalf("ack = %+v", ack)
	}
	if atomic.LoadInt32(&requests) != 0 {
		t.Fatal("未授权 ns 不应触发 GET")
	}
}

func TestDeployNilFrame(t *testing.T) {
	deployer := &Deployer{}
	ack := deployer.Handle(context.Background(), nil)
	if ack == nil || ack.Status != protocol.DeployStatusFailed {
		t.Fatalf("ack = %+v", ack)
	}
}

func cacheEntryFile(t *testing.T, root, digest string) string {
	t.Helper()
	return filepath.Join(root, strings.TrimPrefix(digest, artifact.DigestPrefix), artifactFileName)
}

func TestCacheCollectReclaimsOnlyExpiredUnreferencedEntries(t *testing.T) {
	root := filepath.Join(t.TempDir(), "capabilities")
	c := NewCache(root)
	oldArt, oldDigest, _ := testArtifact(t, "greeter", 1, []string{"sh"})
	newArt, newDigest, _ := testArtifact(t, "greeter", 2, []string{"sh"})
	for _, st := range []struct {
		a      *artifact.Artifact
		digest string
	}{{oldArt, oldDigest}, {newArt, newDigest}} {
		if _, err := c.Store(st.a, st.digest); err != nil {
			t.Fatalf("Store(v%d): %v", st.a.Metadata.Version, err)
		}
	}
	now := time.Now()
	ttl := 7 * 24 * time.Hour
	removed, errs := c.Collect(now, nil, ttl, 0)
	if len(removed) != 0 || len(errs) != 0 {
		t.Fatalf("TTL 内一个都不能删：%+v %+v", removed, errs)
	}
	old := now.Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(cacheEntryFile(t, root, oldDigest), old, old); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	removed, errs = c.Collect(now, map[string]bool{oldDigest: true}, ttl, 0)
	if len(removed) != 0 || len(errs) != 0 {
		t.Fatalf("活跃执行引用的 digest 不能被当成历史版本：%+v %+v", removed, errs)
	}
	if removed, errs = c.Collect(now, map[string]bool{}, ttl, 0); len(errs) != 0 {
		t.Fatalf("Collect: %+v", errs)
	} else if len(removed) != 1 || !strings.Contains(removed[0], strings.TrimPrefix(oldDigest, artifact.DigestPrefix)) {
		t.Fatalf("只该回收过期且无引用的那一条：%+v", removed)
	}
	if c.Has(oldDigest) {
		t.Fatal("过期版本必须真的从缓存里消失")
	}
	if !c.Has(newDigest) {
		t.Fatal("仍在 TTL 内的版本不能删")
	}
	if err := os.Chtimes(cacheEntryFile(t, root, newDigest), old, old); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	if removed, errs = c.Collect(now, map[string]bool{}, ttl, 0); len(removed) != 0 || len(errs) != 0 {
		t.Fatalf("当前版本不按时间回收：%+v %+v", removed, errs)
	}
	if !c.Has(newDigest) {
		t.Fatal("当前版本必须留着（否则中枢每 7 天重推一次同样的字节）")
	}
	if removed, errs = c.Collect(now, map[string]bool{}, 0, 0); len(removed) != 0 || len(errs) != 0 {
		t.Fatalf("两个上限都没给时不许有副作用：%+v %+v", removed, errs)
	}
}

func TestCacheCollectCapsHistoryAndSkipsCorrupt(t *testing.T) {
	root := filepath.Join(t.TempDir(), "capabilities")
	c := NewCache(root)
	digests := make([]string, 0, 3)
	for _, version := range []int{1, 2, 3} {
		a, digest, _ := testArtifact(t, "greeter", version, []string{"sh"})
		if _, err := c.Store(a, digest); err != nil {
			t.Fatalf("Store(%d): %v", version, err)
		}
		stamp := time.Now().Add(time.Duration(version+1) * time.Hour)
		if err := os.Chtimes(cacheEntryFile(t, root, digest), stamp, stamp); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
		digests = append(digests, digest)
	}
	corrupt := strings.Repeat("ab", 32)
	if err := os.MkdirAll(filepath.Join(root, corrupt), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, corrupt, artifactFileName), []byte("not: [valid"), 0o600); err != nil {
		t.Fatal(err)
	}

	removed, errs := c.Collect(time.Now(), map[string]bool{digests[0]: true}, 0, 1)
	if len(errs) != 1 {
		t.Fatalf("损坏条目必须报错而不是被删：%+v", errs)
	}
	if len(removed) != 0 {
		t.Fatalf("keep 钉住的 digest 不能被容量上限挤掉：%+v", removed)
	}
	removed, errs = c.Collect(time.Now(), map[string]bool{}, 0, 1)
	if len(errs) != 1 {
		t.Fatalf("损坏条目必须报错而不是被删：%+v", errs)
	}
	if len(removed) != 1 || !strings.Contains(removed[0], strings.TrimPrefix(digests[0], artifact.DigestPrefix)) {
		t.Fatalf("容量上限=1 只该回收最旧的历史版本 v1：%+v", removed)
	}
	if !c.Has(digests[1]) {
		t.Fatal("最新的历史版本要吃掉那一个预算位")
	}
	if !c.Has(digests[2]) {
		t.Fatal("当前版本必须在容量上限里活下来")
	}
	if _, err := os.Stat(filepath.Join(root, corrupt, artifactFileName)); err != nil {
		t.Fatalf("校验不过的条目不能被删（不能凭猜测回收）：%v", err)
	}
}

// TestCacheCollectKeepsRolledBackVersion 钉住回滚场景（#797 review）：中枢把能力从 v2 部署
// 回 v1 时，v1 的 artifact.yaml 是最近一次写盘的那份。按「version 最大」取当前版本会把
// 正在用的 v1 当历史版本，每 TTL 删一次 → hello 打回 pending → 中枢重推（v2 反而永不回收）。
func TestCacheCollectKeepsRolledBackVersion(t *testing.T) {
	root := filepath.Join(t.TempDir(), "capabilities")
	c := NewCache(root)
	v1, v1Digest, _ := testArtifact(t, "greeter", 1, []string{"sh"})
	v2, v2Digest, _ := testArtifact(t, "greeter", 2, []string{"sh"})
	for _, st := range []struct {
		a      *artifact.Artifact
		digest string
	}{{v1, v1Digest}, {v2, v2Digest}} {
		if _, err := c.Store(st.a, st.digest); err != nil {
			t.Fatalf("Store(v%d): %v", st.a.Metadata.Version, err)
		}
	}
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(cacheEntryFile(t, root, v2Digest), old, old); err != nil {
		t.Fatalf("Chtimes v2: %v", err)
	}
	if err := os.Chtimes(cacheEntryFile(t, root, v1Digest), now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatalf("Chtimes v1: %v", err)
	}

	removed, errs := c.Collect(now, map[string]bool{}, 7*24*time.Hour, 0)
	if len(errs) != 0 {
		t.Fatalf("Collect: %+v", errs)
	}
	if len(removed) != 1 || !strings.Contains(removed[0], strings.TrimPrefix(v2Digest, artifact.DigestPrefix)) {
		t.Fatalf("回滚后只该回收版本更高但已过期的 v2：%+v", removed)
	}
	if !c.Has(v1Digest) {
		t.Fatal("正在用的 v1（最近一次部署）被当成历史版本回收了：中枢会每 TTL 重推一次")
	}
}
