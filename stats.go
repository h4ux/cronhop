package main

import (
	"math"
	"path/filepath"
	"time"
)

type runBar struct {
	Start   time.Time `json:"start"`
	OK      bool      `json:"ok"`
	Skipped bool      `json:"skipped,omitempty"`
	Ms      int64     `json:"ms"`
	Error   string    `json:"error,omitempty"`
	Log     string    `json:"log"`
}

type jobStats struct {
	Uptime   map[string]*float64 `json:"uptime"` // "24h", "7d", "30d": percent of runs that succeeded; null = no runs
	Runs     int                 `json:"runs"`   // last 30 days
	OK       int                 `json:"ok"`
	Failed   int                 `json:"failed"`
	Skipped  int                 `json:"skipped"`
	AvgMs    int64               `json:"avg_ms"`
	LastOK   *time.Time          `json:"last_ok,omitempty"`
	LastFail *time.Time          `json:"last_fail,omitempty"`
	Bars     []runBar            `json:"bars"` // the latest runs, oldest first
}

const statBars = 60

// computeStats summarizes a job's runs. Skipped runs (condition not met) count neither for nor against uptime.
func computeStats(runs []Run, job string, now time.Time) jobStats {
	windows := map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour}
	ok, total := map[string]int{}, map[string]int{}
	st := jobStats{Uptime: map[string]*float64{}, Bars: []runBar{}}
	var sumMs, timed int64
	for _, r := range runs {
		if r.Job != job {
			continue
		}
		ms := r.End.Sub(r.Start).Milliseconds()
		st.Bars = append(st.Bars, runBar{r.Start, r.OK, r.Skipped, ms, r.Error, filepath.Base(r.Log)})
		if len(st.Bars) > statBars {
			st.Bars = st.Bars[1:]
		}
		if r.OK && !r.Skipped {
			t := r.Start
			st.LastOK = &t
		} else if !r.OK {
			t := r.Start
			st.LastFail = &t
		}
		age := now.Sub(r.Start)
		if age > windows["30d"] {
			continue
		}
		st.Runs++
		switch {
		case r.Skipped:
			st.Skipped++
			continue
		case r.OK:
			st.OK++
		default:
			st.Failed++
		}
		sumMs += ms
		timed++
		for name, d := range windows {
			if age <= d {
				total[name]++
				if r.OK {
					ok[name]++
				}
			}
		}
	}
	for name := range windows {
		if total[name] > 0 {
			p := math.Round(float64(ok[name])/float64(total[name])*10000) / 100
			st.Uptime[name] = &p
		} else {
			st.Uptime[name] = nil
		}
	}
	if timed > 0 {
		st.AvgMs = sumMs / timed
	}
	return st
}
