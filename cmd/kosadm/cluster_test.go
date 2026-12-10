package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// kubeconfigFile writes one kubeconfig pointing at server.
func kubeconfigFile(t *testing.T, server string) string {
	t.Helper()
	const name = "cluster"
	encoded, err := clientcmd.Write(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{name: {Server: server, InsecureSkipTLSVerify: true}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{name: {Token: "token"}},
		Contexts:       map[string]*clientcmdapi.Context{name: {Cluster: name, AuthInfo: name}},
		CurrentContext: name,
	})
	if err != nil {
		t.Fatalf("render a kubeconfig: %v", err)
	}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("write the kubeconfig: %v", err)
	}
	return path
}

// TestAwaitCluster__returnsTheConfigOnceTheKernelAnswers pins the bootstrap
// wait: a server that reports its version is the run kernel, and a server that
// never answers is refused after the timeout.
func TestAwaitCluster__returnsTheConfigOnceTheKernelAnswers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"1","minor":"37","gitVersion":"v1.37.0"}`))
	}))
	defer server.Close()
	config, err := awaitCluster(context.Background(), kubeconfigFile(t, server.URL), 5*time.Second)
	if err != nil {
		t.Fatalf("await the kernel: %v", err)
	}
	if config.Host != server.URL {
		t.Fatalf("config host = %q, want %q", config.Host, server.URL)
	}

	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
	}))
	defer silent.Close()
	if _, err := awaitCluster(context.Background(), kubeconfigFile(t, silent.URL), 20*time.Millisecond); err == nil || !strings.Contains(err.Error(), "did not answer within") {
		t.Fatalf("await a silent kernel = %v, want the timeout", err)
	}
}

// TestAwaitCluster__stopsOnTheCallersCancellation pins C-55: an interrupted
// wait reports the caller's cause, not a cluster failure.
func TestAwaitCluster__stopsOnTheCallersCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := awaitCluster(ctx, filepath.Join(t.TempDir(), "absent"), time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("awaitCluster = %v, want the cancellation", err)
	}
}

// TestDefinitions__refusesADirectoryItCannotRead pins the release read: an
// empty, missing or non-directory path is a usage error naming what to pass.
func TestDefinitions__refusesADirectoryItCannotRead(t *testing.T) {
	if _, err := definitions(""); err == nil || !strings.Contains(err.Error(), "--definitions is required") {
		t.Fatalf("definitions(\"\") = %v, want the required-path error", err)
	}
	if _, err := definitions(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("a missing definition directory was accepted")
	}
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write the file: %v", err)
	}
	if _, err := definitions(file); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("definitions(file) = %v, want the directory error", err)
	}
	if _, err := definitions(t.TempDir()); err != nil {
		t.Fatalf("definitions of a directory = %v", err)
	}
}
