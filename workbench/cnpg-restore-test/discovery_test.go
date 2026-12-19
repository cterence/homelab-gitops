package main

import (
	"context"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func newClusterObj(ns, name, storeName, database, size string, major int64) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"})
	obj.SetNamespace(ns)
	obj.SetName(name)

	_ = unstructured.SetNestedField(obj.Object, []any{
		map[string]any{
			"name":       "barman-cloud.cloudnative-pg.io",
			"parameters": map[string]any{"barmanObjectName": storeName},
		},
	}, "spec", "plugins")
	_ = unstructured.SetNestedField(obj.Object, size, "spec", "storage", "size")
	_ = unstructured.SetNestedField(obj.Object, major, "spec", "imageCatalogRef", "major")
	_ = unstructured.SetNestedField(obj.Object, database, "spec", "bootstrap", "initdb", "database")

	return obj
}

func newObjectStoreObj(ns, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "barmancloud.cnpg.io", Version: "v1", Kind: "ObjectStore"})
	obj.SetNamespace(ns)
	obj.SetName(name)
	obj.Object["spec"] = map[string]any{}

	return obj
}

func newBackupObj(ns, name, clusterName, phase string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Backup"})
	obj.SetNamespace(ns)
	obj.SetName(name)

	_ = unstructured.SetNestedField(obj.Object, clusterName, "spec", "cluster", "name")
	_ = unstructured.SetNestedField(obj.Object, phase, "status", "phase")

	return obj
}

// discoveryScheme registers the CNPG GVKs the fake dynamic client must know.
func discoveryScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()

	for _, gvk := range []schema.GroupVersionKind{
		{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"},
		{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Backup"},
		{Group: "barmancloud.cnpg.io", Version: "v1", Kind: "ObjectStore"},
	} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}

	return scheme
}

func TestDiscoverClustersBackupOwnership(t *testing.T) {
	store := newObjectStoreObj("immich", "immich-object-store")
	blue := newClusterObj("immich", "immich-cnpg-cluster-blue", "immich-object-store", "immich", "5Gi", 17)
	green := newClusterObj("immich", "immich-cnpg-cluster-green", "immich-object-store", "immich", "5Gi", 17)
	blueBackup := newBackupObj("immich", "immich-backup-blue", "immich-cnpg-cluster-blue", "completed")
	bluePending := newBackupObj("immich", "immich-backup-pending", "immich-cnpg-cluster-blue", "running")
	greenBackup := newBackupObj("immich", "immich-backup-green", "immich-cnpg-cluster-green", "completed")
	hibernated := newClusterObj("immich", "immich-cnpg-cluster-hibernated", "immich-object-store", "immich", "5Gi", 17)
	hibernated.SetAnnotations(map[string]string{"cnpg.io/hibernation": "on"})

	hibernatedBackup := newBackupObj("immich", "immich-backup-hibernated", "immich-cnpg-cluster-hibernated", "completed")
	hibernationOff := newClusterObj("immich", "immich-cnpg-cluster-off", "immich-object-store", "immich", "5Gi", 17)
	hibernationOff.SetAnnotations(map[string]string{"cnpg.io/hibernation": "off"})

	hibernationOffBackup := newBackupObj("immich", "immich-backup-off", "immich-cnpg-cluster-off", "completed")

	tests := []struct {
		name    string
		objects []runtime.Object
		want    []string
	}{
		{
			name:    "completed backup of another cluster does not count",
			objects: []runtime.Object{store, blue, green, blueBackup},
			want:    []string{"immich-cnpg-cluster-blue"},
		},
		{
			name:    "own completed backup counts",
			objects: []runtime.Object{store, blue, green, blueBackup, greenBackup},
			want:    []string{"immich-cnpg-cluster-blue", "immich-cnpg-cluster-green"},
		},
		{
			name:    "own non-completed backup does not count",
			objects: []runtime.Object{store, blue, bluePending},
			want:    nil,
		},
		{
			name:    "hibernated cluster is skipped despite completed backup",
			objects: []runtime.Object{store, green, hibernated, greenBackup, hibernatedBackup},
			want:    []string{"immich-cnpg-cluster-green"},
		},
		{
			name:    "hibernation off is not skipped",
			objects: []runtime.Object{store, green, hibernationOff, greenBackup, hibernationOffBackup},
			want:    []string{"immich-cnpg-cluster-green", "immich-cnpg-cluster-off"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{dynamic: dynamicfake.NewSimpleDynamicClient(discoveryScheme(), tt.objects...)}

			clusters, err := c.DiscoverClusters(context.Background(), Config{})
			if err != nil {
				t.Fatalf("DiscoverClusters: %v", err)
			}

			var got []string
			for _, ci := range clusters {
				got = append(got, ci.Name)
			}

			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("discovered clusters = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseStorageBytes(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    int64
		wantErr bool
	}{
		{"5Gi", "5Gi", 5 * 1024 * 1024 * 1024, false},
		{"10Gi", "10Gi", 10 * 1024 * 1024 * 1024, false},
		{"1Mi", "1Mi", 1024 * 1024, false},
		{"empty", "", 0, true},
		{"invalid", "abc", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseStorageBytes(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseStorageBytes(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}

			if got != tt.want {
				t.Errorf("parseStorageBytes(%q) = %d, want %d", tt.input, got, tt.want)
			}
		})
	}
}

func TestParseAllDBSizes(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  map[string]int64
	}{
		{
			name:  "single db",
			input: "temporal|12345678",
			want:  map[string]int64{"temporal": 12345678},
		},
		{
			name:  "multiple dbs",
			input: "temporal|12345678\ntemporal_visibility|9876543",
			want:  map[string]int64{"temporal": 12345678, "temporal_visibility": 9876543},
		},
		{
			name:  "with whitespace",
			input: "  temporal  |  12345678  \n  firefly  |  9876  ",
			want:  map[string]int64{"temporal": 12345678, "firefly": 9876},
		},
		{
			name:  "empty output",
			input: "",
			want:  map[string]int64{},
		},
		{
			name:  "malformed lines skipped",
			input: "temporal|12345678\nbadline\ntemporal_visibility|9876",
			want:  map[string]int64{"temporal": 12345678, "temporal_visibility": 9876},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseAllDBSizes(tt.input)
			if len(got) != len(tt.want) {
				t.Fatalf("parseAllDBSizes() got %d entries, want %d", len(got), len(tt.want))
			}

			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("parseAllDBSizes()[%q] = %d, want %d", k, got[k], v)
				}
			}
		})
	}
}

func TestMatchClusterFilter(t *testing.T) {
	tests := []struct {
		name     string
		filter   string
		fullName string
		want     bool
	}{
		{"exact match", "pocket-id/pocket-id-cnpg-cluster", "pocket-id/pocket-id-cnpg-cluster", true},
		{"no match", "pocket-id/*", "vaultwarden/vaultwarden-cnpg-cluster", false},
		{"namespace wildcard", "pocket-id/*", "pocket-id/pocket-id-cnpg-cluster", true},
		{"name wildcard", "*/vaultwarden-cnpg-cluster", "vaultwarden/vaultwarden-cnpg-cluster", true},
		{"comma separated match first", "pocket-id/*,vaultwarden/*", "pocket-id/pocket-id-cnpg-cluster", true},
		{"comma separated match second", "pocket-id/*,vaultwarden/*", "vaultwarden/vaultwarden-cnpg-cluster", true},
		{"comma separated no match", "pocket-id/*,vaultwarden/*", "immich/immich-cnpg-cluster-blue", false},
		{"empty filter matches nothing", "", "any/cluster", false},
		{"partial glob", "pocket-id/pocket*", "pocket-id/pocket-id-cnpg-cluster", true},
		{"question mark wildcard", "pocket-id/pocket-id-cnpg-cluste?", "pocket-id/pocket-id-cnpg-cluster", true},
		{"whitespace trimmed", " pocket-id/* , vaultwarden/* ", "vaultwarden/vaultwarden-cnpg-cluster", true},
		{"invalid glob ignored", "[invalid, pocket-id/*", "pocket-id/pocket-id-cnpg-cluster", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := matchClusterFilter(tt.filter, tt.fullName)
			if got != tt.want {
				t.Errorf("matchClusterFilter(%q, %q) = %v, want %v", tt.filter, tt.fullName, got, tt.want)
			}
		})
	}
}
