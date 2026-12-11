package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/grafana/grafana-foundation-sdk/go/common"
	dashboardv2 "github.com/grafana/grafana-foundation-sdk/go/dashboardv2"
)

// tsPanelViz renders one panel and returns its viz spec, custom field
// config and tooltip options.
func tsPanelViz(t *testing.T, panel *dashboardv2.PanelBuilder) (viz, custom, tooltip map[string]any) {
	t.Helper()

	m := buildManifest(t, dashboardv2.NewDashboardBuilder("test").Panel("panel-1", panel))
	spec := m["spec"].(map[string]any)["elements"].(map[string]any)["panel-1"].(map[string]any)["spec"].(map[string]any)
	viz = spec["vizConfig"].(map[string]any)["spec"].(map[string]any)
	custom = viz["fieldConfig"].(map[string]any)["defaults"].(map[string]any)["custom"].(map[string]any)
	tooltip = viz["options"].(map[string]any)["tooltip"].(map[string]any)

	return viz, custom, tooltip
}

func TestTimeseriesVizOptions(t *testing.T) {
	tests := []struct {
		name        string
		opts        []tsOption
		wantCustom  map[string]any
		wantTooltip map[string]any
		stacked     bool
		dashed      bool
	}{
		{
			name: "defaults",
			wantCustom: map[string]any{
				"drawStyle": "line", "gradientMode": "none",
				"lineInterpolation": "linear", "lineWidth": float64(1),
				"fillOpacity": float64(10), "showPoints": "auto",
			},
			wantTooltip: map[string]any{"mode": "single", "sort": "none"},
		},
		{
			name:   "dashed threshold style",
			opts:   []tsOption{tsDashedThresholds()},
			dashed: true,
			wantTooltip: map[string]any{
				"mode": "single", "sort": "none",
			},
		},
		{
			name:    "stacked",
			opts:    []tsOption{tsStacked()},
			stacked: true,
			wantTooltip: map[string]any{
				"mode": "single", "sort": "none",
			},
		},
		{
			name:       "bar draw style",
			opts:       []tsOption{tsDrawStyle(common.GraphDrawStyleBars)},
			wantCustom: map[string]any{"drawStyle": "bars"},
			wantTooltip: map[string]any{
				"mode": "single", "sort": "none",
			},
		},
		{
			name:       "opacity gradient",
			opts:       []tsOption{tsGradient(common.GraphGradientModeOpacity)},
			wantCustom: map[string]any{"gradientMode": "opacity"},
			wantTooltip: map[string]any{
				"mode": "single", "sort": "none",
			},
		},
		{
			name:       "step-after interpolation",
			opts:       []tsOption{tsInterpolation(common.LineInterpolationStepAfter)},
			wantCustom: map[string]any{"lineInterpolation": "stepAfter"},
			wantTooltip: map[string]any{
				"mode": "single", "sort": "none",
			},
		},
		{
			name:       "zero line width",
			opts:       []tsOption{tsLineWidth(0)},
			wantCustom: map[string]any{"lineWidth": float64(0)},
			wantTooltip: map[string]any{
				"mode": "single", "sort": "none",
			},
		},
		{
			name:        "multi tooltip",
			opts:        []tsOption{tsTooltip(common.TooltipDisplayModeMulti, common.SortOrderDescending)},
			wantTooltip: map[string]any{"mode": "multi", "sort": "desc"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			panel := timeseriesViz(1, "test", "short",
				[]dashboardv2.Threshold{thresholdStep("green", 0)}, 10,
				[]*dashboardv2.TargetBuilder{promTarget("A", "up", "{{instance}}", false)}, tt.opts...)

			viz, custom, tooltip := tsPanelViz(t, panel)

			for key, want := range tt.wantCustom {
				if custom[key] != want {
					t.Errorf("custom[%q]: got %v, want %v", key, custom[key], want)
				}
			}

			if _, ok := custom["stacking"]; ok != tt.stacked {
				t.Errorf("custom[\"stacking\"] present: got %v, want %v", ok, tt.stacked)
			}

			if tt.stacked && !reflect.DeepEqual(custom["stacking"], map[string]any{"mode": "normal", "group": "A"}) {
				t.Errorf("custom[\"stacking\"]: got %v, want normal/A", custom["stacking"])
			}

			if _, ok := custom["thresholdsStyle"]; ok != tt.dashed {
				t.Errorf("custom[\"thresholdsStyle\"] present: got %v, want %v", ok, tt.dashed)
			}

			if tt.dashed && !reflect.DeepEqual(custom["thresholdsStyle"], map[string]any{"mode": "dashed"}) {
				t.Errorf("custom[\"thresholdsStyle\"]: got %v, want dashed", custom["thresholdsStyle"])
			}

			if !reflect.DeepEqual(tooltip, tt.wantTooltip) {
				t.Errorf("tooltip: got %v, want %v", tooltip, tt.wantTooltip)
			}

			legend := viz["options"].(map[string]any)["legend"].(map[string]any)

			wantLegend := map[string]any{"displayMode": "list", "placement": "bottom", "showLegend": true, "calcs": []any{}}
			if !reflect.DeepEqual(legend, wantLegend) {
				t.Errorf("legend: got %v, want %v", legend, wantLegend)
			}
		})
	}
}

func TestTimeseriesVizQueriesAndTransform(t *testing.T) {
	tests := []struct {
		name              string
		targets           []*dashboardv2.TargetBuilder
		transform         *dashboardv2.TransformationBuilder
		wantQueries       int
		wantTransformLens int
	}{
		{
			name:        "single target",
			targets:     []*dashboardv2.TargetBuilder{promTarget("A", "up", "{{instance}}", false)},
			wantQueries: 1,
		},
		{
			name: "two targets",
			targets: []*dashboardv2.TargetBuilder{
				promTarget("A", "up", "{{instance}}", false),
				promTarget("B", "up == 0", "{{instance}}", false),
			},
			wantQueries: 2,
		},
		{
			name:              "transformed",
			targets:           []*dashboardv2.TargetBuilder{promTarget("A", "up", "{{instance}}", false)},
			transform:         renameByRegex(`.+`),
			wantQueries:       1,
			wantTransformLens: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			panel := timeseriesViz(1, "test", "short",
				[]dashboardv2.Threshold{thresholdStep("green", 0)}, 10, tt.targets,
				tsTransform(tt.transform))

			m := buildManifest(t, dashboardv2.NewDashboardBuilder("test").Panel("panel-1", panel))
			spec := m["spec"].(map[string]any)["elements"].(map[string]any)["panel-1"].(map[string]any)["spec"].(map[string]any)
			data := spec["data"].(map[string]any)["spec"].(map[string]any)

			queries := data["queries"].([]any)
			if len(queries) != tt.wantQueries {
				t.Errorf("query count: got %d, want %d", len(queries), tt.wantQueries)
			}

			transforms := data["transformations"].([]any)
			if len(transforms) != tt.wantTransformLens {
				t.Errorf("transformation count: got %d, want %d", len(transforms), tt.wantTransformLens)
			}
		})
	}
}

// TestRegeneratedDashboardsMatchCommitted pins the generated JSON to the
// committed dashboards: refactoring the builders must not change output.
func TestRegeneratedDashboardsMatchCommitted(t *testing.T) {
	for _, d := range dashboards {
		t.Run(d.filename, func(t *testing.T) {
			dir := t.TempDir()
			if err := writeDashboard(d, dir); err != nil {
				t.Fatalf("writing dashboard: %v", err)
			}

			got, err := os.ReadFile(filepath.Join(dir, d.filename))
			if err != nil {
				t.Fatalf("reading generated dashboard: %v", err)
			}

			want, err := os.ReadFile(filepath.Join("..", "..", "k8s-apps", "kube-prometheus-stack", "dashboards", d.filename))
			if err != nil {
				t.Fatalf("reading committed dashboard: %v", err)
			}

			if !bytes.Equal(got, want) {
				t.Errorf("regenerated %s does not match the committed JSON", d.filename)
			}
		})
	}
}
