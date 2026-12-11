package main

import (
	"github.com/grafana/grafana-foundation-sdk/go/common"
	dashboardv2 "github.com/grafana/grafana-foundation-sdk/go/dashboardv2"
	"github.com/grafana/grafana-foundation-sdk/go/timeseries"
)

// tsOption overrides a timeseriesViz default; defaults are the shared
// baseline: line style, no gradient, linear interpolation, width 1,
// single-series unsorted tooltip, classic palette, list legend at bottom.
type tsOption func(*tsConfig)

type tsConfig struct {
	drawStyle        common.GraphDrawStyle
	gradient         common.GraphGradientMode
	interpolation    common.LineInterpolation
	lineWidth        float64
	stacked          bool
	dashedThresholds bool
	tooltipMode      common.TooltipDisplayMode
	tooltipSort      common.SortOrder
	transform        *dashboardv2.TransformationBuilder
}

// timeseriesViz builds a timeseries panel from the per-panel specifics:
// identity, unit, threshold steps, fill opacity, and query targets.
func timeseriesViz(id float64, title, unit string, steps []dashboardv2.Threshold, fillOpacity float64, targets []*dashboardv2.TargetBuilder, opts ...tsOption) *dashboardv2.PanelBuilder {
	cfg := tsConfig{
		drawStyle:     common.GraphDrawStyleLine,
		gradient:      common.GraphGradientModeNone,
		interpolation: common.LineInterpolationLinear,
		lineWidth:     1,
		tooltipMode:   common.TooltipDisplayModeSingle,
		tooltipSort:   common.SortOrderNone,
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	viz := timeseries.NewVisualizationV2Builder().
		Unit(unit).
		ColorScheme(dashboardv2.NewFieldColorBuilder().Mode(dashboardv2.FieldColorModeIdPaletteClassic)).
		Thresholds(thresholds(steps...)).
		DrawStyle(cfg.drawStyle).
		FillOpacity(fillOpacity).
		GradientMode(cfg.gradient).
		LineInterpolation(cfg.interpolation).
		LineWidth(cfg.lineWidth).
		ShowPoints(common.VisibilityModeAuto).
		Legend(common.NewVizLegendOptionsBuilder().
			DisplayMode(common.LegendDisplayModeList).
			Placement(common.LegendPlacementBottom).
			ShowLegend(true)).
		Tooltip(common.NewVizTooltipOptionsBuilder().
			Mode(cfg.tooltipMode).
			Sort(cfg.tooltipSort))

	if cfg.stacked {
		viz = viz.Stacking(common.NewStackingConfigBuilder().Mode(common.StackingModeNormal).Group("A"))
	}

	if cfg.dashedThresholds {
		viz = viz.ThresholdsStyle(common.NewGraphThresholdsStyleConfigBuilder().Mode(common.GraphThresholdsStyleModeDashed))
	}

	group := dashboardv2.NewQueryGroupBuilder()
	for _, target := range targets {
		group = group.Target(target)
	}

	if cfg.transform != nil {
		group = group.Transformation(cfg.transform)
	}

	return dashboardv2.NewPanelBuilder().
		Id(id).
		Title(title).
		Data(group).
		Visualization(viz)
}

func tsDrawStyle(style common.GraphDrawStyle) tsOption {
	return func(c *tsConfig) { c.drawStyle = style }
}

func tsGradient(mode common.GraphGradientMode) tsOption {
	return func(c *tsConfig) { c.gradient = mode }
}

func tsInterpolation(mode common.LineInterpolation) tsOption {
	return func(c *tsConfig) { c.interpolation = mode }
}

func tsLineWidth(width float64) tsOption {
	return func(c *tsConfig) { c.lineWidth = width }
}

func tsStacked() tsOption {
	return func(c *tsConfig) { c.stacked = true }
}

func tsDashedThresholds() tsOption {
	return func(c *tsConfig) { c.dashedThresholds = true }
}

func tsTooltip(mode common.TooltipDisplayMode, sort common.SortOrder) tsOption {
	return func(c *tsConfig) { c.tooltipMode = mode; c.tooltipSort = sort }
}

func tsTransform(transform *dashboardv2.TransformationBuilder) tsOption {
	return func(c *tsConfig) { c.transform = transform }
}
