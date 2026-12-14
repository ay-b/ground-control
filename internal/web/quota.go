package web

import (
	"fmt"
	"math"
	"time"

	"ground-control/internal/hub"
	"ground-control/internal/proto"
)

// The use of a window, in percent, from which its number is orange and from which it is red.
const (
	quotaWarnAt = 60
	quotaHotAt  = 90
)

// quotaWin is one window of an account's limits, as the top bar shows it.
type quotaWin struct {
	Label    string // "5 h" or "7 d"
	Pct      int
	Level    string // ok, warn or hot
	ResetsMs int64
	Reset    string // when it resets, as the page first draws it; the ticker keeps it true
	// Limit is "lim" for a 5 h window that is used up and not yet reset, "rst" when its reset has passed and no newer reading
	// has come, and "" otherwise. Count is the countdown as the page first draws it; the browser ticks it from ResetsMs.
	Limit string
	Count string
}

// quotaAcct is one account in the top bar.
type quotaAcct struct {
	Provider string
	Name     string
	NoData   bool
	Stale    bool
	AtMs     int64
	Age      string
	Wins     []quotaWin
	Tip      string
	Limited  bool   // the 5 h window is used up and not yet reset
	Rest     string // the tip of the windows that are not in the limit state; the browser puts the countdown before it
}

func quotaLevel(pct int) string {
	switch {
	case pct >= quotaHotAt:
		return "hot"
	case pct >= quotaWarnAt:
		return "warn"
	}
	return "ok"
}

func quotaPct(utilization float64) int {
	return int(math.Min(100, math.Max(0, math.Round(utilization*100))))
}

// untilText says how long until a time, as the ticker does: minutes, then hours and minutes, then the day.
func untilText(now, at time.Time) string {
	d := at.Sub(now)
	switch {
	case d <= 0:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(math.Ceil(d.Minutes())))
	case d < 24*time.Hour:
		m := int(math.Ceil(d.Minutes()))
		return fmt.Sprintf("%d h %02d min", m/60, m%60)
	}
	return at.Format("Mon 15:04")
}

// countdownText says how long until a time as the limit countdown does: hours and minutes from an hour on, then minutes
// and seconds, then seconds. It is never negative. The browser's countdown in dashboard.html must give the same text.
func countdownText(now, at time.Time) string {
	s := int(math.Ceil(at.Sub(now).Seconds()))
	switch {
	case s <= 0:
		return "0 s"
	case s < 60:
		return fmt.Sprintf("%d s", s)
	case s < 3600:
		return fmt.Sprintf("%d min %02d s", s/60, s%60)
	case s < 24*3600:
		m := (s + 59) / 60
		return fmt.Sprintf("%d h %02d min", m/60, m%60)
	}
	return at.Format("Mon 15:04")
}

// quotaAccounts makes the top bar's accounts of the readings the hub holds. With none yet there is still one, which says
// so: an empty bar would not tell a missing reading from a broken page.
func quotaAccounts(readings []hub.QuotaReading, now time.Time, zone *time.Location) []quotaAcct {
	out := []quotaAcct{}
	for _, r := range readings {
		a := quotaAcct{Provider: r.Provider, Name: providerName(r.Provider), AtMs: r.At}
		age := now.Sub(time.UnixMilli(r.At))
		a.Stale = age > hub.QuotaStaleAfter
		a.Age = ago(now.UnixMilli(), r.At)
		for _, w := range []struct {
			label string
			win   *proto.QuotaWindow
		}{{"5 h", r.FiveHour}, {"7 d", r.SevenDay}} {
			if w.win == nil {
				continue
			}
			pct := quotaPct(w.win.Utilization)
			at := time.Unix(w.win.ResetsAt, 0).In(zone)
			win := quotaWin{Label: w.label, Pct: pct, Level: quotaLevel(pct), ResetsMs: at.UnixMilli(), Reset: untilText(now, at)}
			if w.label == "5 h" && (w.win.Utilization >= 1 || w.win.Status == "rejected") {
				win.Limit, win.Count = "lim", countdownText(now, at)
				if !at.After(now) {
					win.Limit = "rst"
				}
			}
			a.Wins = append(a.Wins, win)
			switch win.Limit {
			case "lim":
				a.Limited = true
				a.Tip += fmt.Sprintf("%s limit reached, resets in %s; ", w.label, win.Count)
			case "rst":
				a.Tip += fmt.Sprintf("%s limit reset; ", w.label)
			default:
				a.Tip += fmt.Sprintf("%s %d%%, resets in %s; ", w.label, pct, untilText(now, at))
				a.Rest += fmt.Sprintf("%s %d%%, resets in %s; ", w.label, pct, untilText(now, at))
			}
		}
		a.Tip = a.Name + ": " + a.Tip
		out = append(out, a)
	}
	if len(out) == 0 {
		out = append(out, quotaAcct{Provider: "claude", Name: "Claude", NoData: true, Tip: "Claude: no reading of the limits yet"})
	}
	return out
}

func providerName(p string) string {
	if p == "claude" {
		return "Claude"
	}
	return p
}
