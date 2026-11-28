package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/chart"
	"github.com/tk103331/mymcp/internal/store"
	"github.com/tk103331/mymcp/locales"
)

func (a *app) loadUsage() {
	if a.usage == nil {
		a.usageError = "usage database unavailable"
		return
	}
	ctx := context.Background()
	since := time.Now().Add(-a.usageSince)
	summary, err := a.usage.UsageSummary(ctx, since)
	if err != nil {
		a.usageError = err.Error()
		return
	}
	calls, err := a.usage.RecentCallsSince(ctx, since, 50)
	if err != nil {
		a.usageError = err.Error()
		return
	}
	series, err := a.usage.UsageSeries(ctx, since)
	if err != nil {
		a.usageError = err.Error()
		return
	}
	a.usageSummary, a.usageCalls, a.usageSeries, a.usageError = summary, calls, series, ""
}

func (a *app) usagePage(c *ui.Context, t *ui.Theme, msgs locales.Messages) {
	if a.usage == nil {
		ui.Column(c).Fill().Center().Gap(10).Children(func() {
			a.iconTile(c, t, iconChart, 44, 20)
			ui.Text(c, msgs.UsageUnavailable()).FontSize(15).Bold()
			ui.Text(c, msgs.UsageNoCallsHint()).FontSize(12).TextColor(t.TextMuted)
		})
		return
	}
	if a.usageSummary == nil && a.usageError == "" {
		a.loadUsage()
	}
	if a.usageError != "" {
		ui.Column(c).Fill().Center().Gap(10).Children(func() {
			ui.Text(c, msgs.UsageUnavailable()).FontSize(15).Bold()
			ui.Text(c, a.usageError).FontSize(12).TextColor(t.Danger)
			if ui.Button(c, msgs.UsageRefresh()).Clicked() {
				a.loadUsage()
			}
		})
		return
	}

	ui.Scroll(c).Grow(1).Padding(30, 28, 26, 28).Children(func() {
		ui.Column(c).Gap(18).Children(func() {
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(4).Children(func() {
					ui.Text(c, msgs.UsageTitle()).FontSize(24).Bold()
					ui.Text(c, msgs.UsageSubtitle()).FontSize(12.5).TextColor(t.TextMuted)
				})
				ui.Spacer(c)
				a.usageRangeMenu(c, t, msgs)
				if ui.Button(c, msgs.UsageRefresh()).Clicked() {
					a.loadUsage()
				}
			})

			summary := a.usageSummary
			if summary == nil {
				ui.Text(c, msgs.UsageNoCalls()).FontSize(12).TextColor(t.TextMuted)
				return
			}
			ui.Grid(c).Columns(3).Gap(12).Children(func() {
				a.usageCard(c, t, msgs.UsageCalls(), fmt.Sprint(summary.Calls))
				errors := fmt.Sprint(summary.Errors)
				if summary.Calls > 0 {
					errors = fmt.Sprintf("%d (%.1f%%)", summary.Errors, float64(summary.Errors)/float64(summary.Calls)*100)
				}
				a.usageCard(c, t, msgs.UsageErrors(), errors)
				a.usageCard(c, t, msgs.UsageP95(), fmt.Sprintf("%.0f ms", summary.P95MS))
				a.usageCard(c, t, msgs.UsageAvg(), fmt.Sprintf("%.0f ms", summary.AvgMS))
				a.usageCard(c, t, msgs.UsageServers(), fmt.Sprint(summary.Servers))
				a.usageCard(c, t, msgs.UsageTools(), fmt.Sprint(summary.Tools))
			})

			if len(a.usageSeries) > 0 && summary.Calls > 0 {
				card := ui.Column(c).Padding(18).Gap(10).Radius(14).Background(t.Surface).Border(1, t.Border)
				card.Children(func() {
					ui.Text(c, msgs.UsageTrend()).FontSize(14).Bold()
					bars := usageBars(a.usageSeries, a.usageSince)
					maxCalls := int64(1)
					for _, bar := range bars {
						if bar.calls > maxCalls {
							maxCalls = bar.calls
						}
					}
					y := chart.NewLinear(0, float64(maxCalls)).Nice(4)
					// Label at most every so many bars, so the axis
					// stays readable on a month of days.
					labels := make([]string, len(bars))
					step := (len(bars) + 7) / 8
					for i, bar := range bars {
						if i%step == 0 {
							labels[i] = bar.label
						}
					}
					x := chart.NewBand(labels...).Padding(0.25, 0)
					chart.Plot(c, chart.Axes{Left: y.Ticks(4), Bottom: x.Ticks()}, func(area ui.Element) {
						for i, bar := range bars {
							chart.Rect(c, x.Band(i), y.Span(0, float64(bar.calls))).
								Background(t.Accent).Radius(3)
							if bar.errors > 0 {
								// The red cap of a bar is its errors.
								chart.Rect(c, x.Band(i), y.Span(float64(bar.calls-bar.errors), float64(bar.calls))).
									Background(t.Danger).Radius(3)
							}
						}
					}).Height(170).Gap(8)
					ui.Row(c).Gap(14).AlignItems(ui.Center).Children(func() {
						ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
							ui.Box(c).Size(8, 8).Radius(2).Background(t.Accent)
							ui.Text(c, msgs.UsageCalls()).FontSize(10.5).TextColor(t.TextMuted)
						})
						ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
							ui.Box(c).Size(8, 8).Radius(2).Background(t.Danger)
							ui.Text(c, msgs.UsageErrors()).FontSize(10.5).TextColor(t.TextMuted)
						})
					})
				})
			}

			card := ui.Column(c).Padding(18).Gap(10).Radius(14).Background(t.Surface).Border(1, t.Border)
			card.Children(func() {
				ui.Text(c, msgs.UsageTopTools()).FontSize(14).Bold()
				if summary == nil || len(summary.Top) == 0 {
					ui.Text(c, msgs.UsageNoCalls()).FontSize(12).TextColor(t.TextMuted).Padding(4, 0)
					return
				}
				rows := summary.Top
				columns := []ui.TableColumn{
					{Title: msgs.UsageServer()},
					{Title: msgs.UsageTool()},
					{Title: msgs.UsageCallsShort(), Width: 80, Align: ui.End},
					{Title: msgs.UsageAvgShort(), Width: 90, Align: ui.End},
					{Title: msgs.UsageStatus(), Width: 90},
				}
				ui.Table(c, nil, columns, len(rows), func(row, col int) {
					stat := rows[row]
					switch col {
					case 0:
						ui.Text(c, stat.Server).FontSize(12).SingleLine()
					case 1:
						ui.Text(c, stat.Tool).FontSize(12).Bold().SingleLine()
					case 2:
						ui.Textf(c, "%d", stat.Calls).FontSize(12)
					case 3:
						ui.Textf(c, "%.0f ms", stat.AvgMS).FontSize(12)
					case 4:
						color := t.Success
						if stat.Status != "ok" {
							color = t.Danger
						}
						ui.Text(c, stat.Status).FontSize(11).TextColor(color)
					}
				})
			})

			callersCard := ui.Column(c).Padding(18).Gap(10).Radius(14).Background(t.Surface).Border(1, t.Border)
			callersCard.Children(func() {
				ui.Text(c, msgs.UsageCallers()).FontSize(14).Bold()
				if len(summary.Callers) == 0 {
					ui.Text(c, msgs.UsageNoCalls()).FontSize(12).TextColor(t.TextMuted).Padding(4, 0)
					return
				}
				rows := summary.Callers
				columns := []ui.TableColumn{
					{Title: msgs.UsageCaller()},
					{Title: msgs.UsageCallsShort(), Width: 90, Align: ui.End},
					{Title: msgs.UsageErrors(), Width: 90, Align: ui.End},
					{Title: msgs.UsageAvgShort(), Width: 110, Align: ui.End},
				}
				ui.Table(c, nil, columns, len(rows), func(row, col int) {
					stat := rows[row]
					switch col {
					case 0:
						ui.Text(c, stat.Caller).FontSize(12).Bold().SingleLine()
					case 1:
						ui.Textf(c, "%d", stat.Calls).FontSize(12)
					case 2:
						ui.Textf(c, "%d", stat.Errors).FontSize(12)
					case 3:
						ui.Textf(c, "%.0f ms", stat.AvgMS).FontSize(12)
					}
				})
			})

			callsCard := ui.Column(c).Padding(18).Gap(10).Radius(14).Background(t.Surface).Border(1, t.Border)
			callsCard.Children(func() {
				ui.Text(c, msgs.UsageRecentCalls()).FontSize(14).Bold()
				if len(a.usageCalls) == 0 {
					ui.Text(c, msgs.UsageNoCalls()).FontSize(12).TextColor(t.TextMuted).Padding(4, 0)
					return
				}
				rows := a.usageCalls
				columns := []ui.TableColumn{
					{Title: msgs.UsageTime(), Width: 90},
					{Title: msgs.UsageCaller(), Width: 110},
					{Title: msgs.UsageServer()},
					{Title: msgs.UsageTool()},
					{Title: msgs.UsageStatus(), Width: 90},
					{Title: msgs.UsageLatency(), Width: 90, Align: ui.End},
				}
				ui.Table(c, nil, columns, len(rows), func(row, col int) {
					call := rows[row]
					switch col {
					case 0:
						ui.Text(c, call.Time.Format("15:04:05")).FontSize(11.5).TextColor(t.TextMuted)
					case 1:
						ui.Text(c, call.Caller).FontSize(11.5).TextColor(t.TextMuted).SingleLine()
					case 2:
						ui.Text(c, call.Server).FontSize(12).SingleLine()
					case 3:
						ui.Text(c, call.Tool).FontSize(12).SingleLine()
					case 4:
						color := t.Success
						if call.Status != "ok" {
							color = t.Danger
						}
						ui.Text(c, call.Status).FontSize(11).TextColor(color)
					case 5:
						ui.Textf(c, "%d ms", call.LatencyMS).FontSize(11.5).TextColor(t.TextMuted)
					}
				})
			})
		})
	})
}

func (a *app) usageCard(c *ui.Context, t *ui.Theme, label, value string) {
	ui.Column(c).Padding(14, 16).Gap(3).Radius(12).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Text(c, value).FontSize(22).Bold()
		ui.Text(c, label).FontSize(11).TextColor(t.TextMuted)
	})
}

func (a *app) usageRangeMenu(c *ui.Context, t *ui.Theme, msgs locales.Messages) {
	label := msgs.UsageLast24h()
	switch a.usageSince {
	case 7 * 24 * time.Hour:
		label = msgs.UsageLast7d()
	case 30 * 24 * time.Hour:
		label = msgs.UsageLast30d()
	}
	ui.MenuButton(c, label, func(m *ui.Menu) {
		for _, option := range []struct {
			label string
			since time.Duration
		}{
			{msgs.UsageLast24h(), 24 * time.Hour},
			{msgs.UsageLast7d(), 7 * 24 * time.Hour},
			{msgs.UsageLast30d(), 30 * 24 * time.Hour},
		} {
			option := option
			if m.Item(option.label).Radio(true).Checked(a.usageSince == option.since).Chosen() {
				a.usageSince = option.since
				a.loadUsage()
			}
		}
	}).Height(30).Padding(0, 12).Radius(8).Border(1, t.Border).FontSize(12)
}

// usageBar is one bar of the usage trend chart.
type usageBar struct {
	label  string
	calls  int64
	errors int64
}

// usageBars re-buckets the hourly series into the bars of the trend chart,
// filling the gaps so quiet hours and days show as zero rather than
// disappearing: hours for the last day, days for longer ranges.
func usageBars(points []*store.UsagePoint, since time.Duration) []usageBar {
	byBucket := make(map[string]*store.UsagePoint, len(points))
	for _, point := range points {
		byBucket[point.Bucket] = point
	}
	if since <= 24*time.Hour {
		now := time.Now()
		hour := now.Truncate(time.Hour)
		bars := []usageBar{}
		for at := hour.Add(-(since - time.Hour)); !at.After(hour); at = at.Add(time.Hour) {
			bar := usageBar{label: at.Format("15:00")}
			if point := byBucket[at.Format("2006-01-02T15:00")]; point != nil {
				bar.calls, bar.errors = point.Calls, point.Errors
			}
			bars = append(bars, bar)
		}
		return bars
	}
	// Longer ranges sum the hours of each day.
	byDay := make(map[string]usageBar)
	for _, point := range points {
		day := strings.SplitN(point.Bucket, "T", 2)[0]
		bar := byDay[day]
		bar.calls += point.Calls
		bar.errors += point.Errors
		byDay[day] = bar
	}
	bars := []usageBar{}
	today := time.Now()
	days := int(since / (24 * time.Hour))
	for i := days; i >= 0; i-- {
		at := today.AddDate(0, 0, -i)
		bar := byDay[at.Format("2006-01-02")]
		bar.label = at.Format("01-02")
		bars = append(bars, bar)
	}
	return bars
}
