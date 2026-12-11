package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// fakePrometheus returns a JSON response simulating Prometheus API output
// for node_filesystem_avail_bytes with multiple series (one per node).
func fakePrometheus(t *testing.T, series []struct {
	instance   string
	mountpoint string
	value      int64
}) *httptest.Server {
	t.Helper()

	results := make([]struct {
		Metric map[string]string `json:"metric"`
		Value  [2]any            `json:"value"`
	}, len(series))

	for i, s := range series {
		results[i] = struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		}{
			Metric: map[string]string{
				"instance":   s.instance,
				"mountpoint": s.mountpoint,
				"fstype":     "ext4",
			},
			Value: [2]any{1788175007, formatInt64(s.value)},
		}
	}

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"status": "success",
			"data": map[string]any{
				"result": results,
			},
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func formatInt64(v int64) string {
	return strconv.FormatInt(v, 10)
}

func TestQueryPrometheusMin_MultipleNodes(t *testing.T) {
	series := []struct {
		instance   string
		mountpoint string
		value      int64
	}{
		{"192.168.1.141:9100", "/mnt/mx500-02", 1451956625408}, // homelab3 ~1.35 TiB
		{"192.168.1.54:9100", "/mnt/mx500-01", 1451947438080},  // homelab2 ~1.35 TiB
	}

	srv := fakePrometheus(t, series)
	defer srv.Close()

	got, err := queryPrometheusMin(srv.URL, "/mnt/mx500-0.")
	if err != nil {
		t.Fatalf("queryPrometheusMin: %v", err)
	}

	want := int64(1451947438080) // homelab2 has less
	if got != want {
		t.Errorf("got %d, want %d (min of the two nodes)", got, want)
	}
}

func TestQueryPrometheusMin_SingleNode(t *testing.T) {
	series := []struct {
		instance   string
		mountpoint string
		value      int64
	}{
		{"192.168.1.141:9100", "/mnt/mx500-02", 1451956625408},
	}

	srv := fakePrometheus(t, series)
	defer srv.Close()

	got, err := queryPrometheusMin(srv.URL, "/mnt/mx500-0.")
	if err != nil {
		t.Fatalf("queryPrometheusMin: %v", err)
	}

	if got != 1451956625408 {
		t.Errorf("got %d, want 1451956625408", got)
	}
}

func TestQueryPrometheusMin_EmptyResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"status": "success",
			"data":   map[string]any{"result": []any{}},
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	_, err := queryPrometheusMin(srv.URL, "/mnt/mx500-0.")
	if err == nil {
		t.Fatal("expected error for empty result, got nil")
	}
}

func TestQueryPrometheusMin_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	_, err := queryPrometheusMin(srv.URL, "/mnt/mx500-0.")
	if err == nil {
		t.Fatal("expected error for HTTP 503, got nil")
	}
}

func TestQueryPrometheusMin_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[{"metric":{"instance":"n:9100","mountpoint":"/mnt/mx500-01"},"value":[1788175007,"1000"]}]}}`))
	}))
	defer srv.Close()

	orig := promHTTPClient.Timeout

	promHTTPClient.Timeout = 50 * time.Millisecond
	defer func() { promHTTPClient.Timeout = orig }()

	start := time.Now()

	_, err := queryPrometheusMin(srv.URL, "/mnt/mx500-0.")
	if err == nil {
		t.Fatal("expected timeout error from wedged prometheus, got nil")
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("query took %v, expected fast timeout", elapsed)
	}
}

func TestComputeMaxConcurrency(t *testing.T) {
	const GiB = 1024 * 1024 * 1024

	tests := []struct {
		name   string
		avail  int64
		margin float64
		conc   int
		sizes  []int64
		want   int
	}{
		{
			name:   "auto fits only one cluster",
			avail:  8 * GiB, // 2 clusters: (5+1)*1.5=9GiB > 8; one: 5*1.5=7.5GiB fits
			margin: 1.5,
			conc:   0,
			sizes:  []int64{5 * GiB, 1 * GiB},
			want:   1,
		},
		{
			name:   "auto fits all clusters",
			avail:  10 * GiB,
			margin: 1.5,
			conc:   0,
			sizes:  []int64{5 * GiB, 1 * GiB},
			want:   2,
		},
		{
			name:   "fixed concurrency clamped to cluster count",
			avail:  10 * GiB,
			margin: 1.5,
			conc:   5,
			sizes:  []int64{5 * GiB, 1 * GiB},
			want:   2,
		},
		{
			name:   "fixed concurrency insufficient disk",
			avail:  5 * GiB, // (5+1)*1.5=9GiB > 5
			margin: 1.5,
			conc:   2,
			sizes:  []int64{5 * GiB, 1 * GiB},
			want:   0,
		},
		{
			name:   "auto insufficient for even one cluster",
			avail:  1 * GiB,
			margin: 1.5,
			conc:   0,
			sizes:  []int64{5 * GiB},
			want:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			series := []struct {
				instance   string
				mountpoint string
				value      int64
			}{{"192.168.1.141:9100", "/mnt/mx500-02", tt.avail}}

			srv := fakePrometheus(t, series)
			defer srv.Close()

			clusters := make([]ClusterInfo, len(tt.sizes))
			for i, s := range tt.sizes {
				clusters[i] = ClusterInfo{StorageBytes: s}
			}

			cfg := Config{
				Concurrency:             tt.conc,
				CapacityMargin:          tt.margin,
				CapacityMountpointRegex: "/mnt/mx500-0.",
				PrometheusURL:           srv.URL,
			}

			got, err := computeMaxConcurrency(cfg, clusters)
			if err != nil {
				t.Fatalf("computeMaxConcurrency: %v", err)
			}

			if got != tt.want {
				t.Errorf("computeMaxConcurrency() = %d, want %d", got, tt.want)
			}
		})
	}
}
