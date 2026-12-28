package analytics

import (
	"time"

	"github.com/veksa/clowdr/internal/config"
)

// period is what one digest tells of: a day, a week from Monday to Sunday or a calendar month (UTC).
type period struct {
	kind     string    // config.DigestDay, DigestWeek or DigestMonth
	from, to time.Time // the first day and the last one
}

// periodOf is the period of a kind that has the day in it.
func periodOf(kind string, day time.Time) period {
	day = day.UTC().Truncate(24 * time.Hour)
	switch kind {
	case config.DigestWeek:
		from := day.AddDate(0, 0, -(int(day.Weekday())+6)%7)
		return period{kind, from, from.AddDate(0, 0, 6)}
	case config.DigestMonth:
		from := day.AddDate(0, 0, 1-day.Day())
		return period{kind, from, from.AddDate(0, 1, -1)}
	}
	return period{config.DigestDay, day, day}
}

// lastPeriod is the last one that is over.
func lastPeriod(kind string, now time.Time) period { return periodOf(kind, now).back(1) }

// back is the period n before.
func (s period) back(n int) period {
	switch s.kind {
	case config.DigestWeek:
		return periodOf(s.kind, s.from.AddDate(0, 0, -7*n))
	case config.DigestMonth:
		return periodOf(s.kind, s.from.AddDate(0, -n, 0))
	}
	return periodOf(s.kind, s.from.AddDate(0, 0, -n))
}

// cohorts are how many periods ago the people came whose return the digest tells, and the letter
// they are counted with.
func (s period) cohorts() (string, []int) {
	switch s.kind {
	case config.DigestWeek:
		return "W", []int{1, 4}
	case config.DigestMonth:
		return "M", []int{1}
	}
	return "D", []int{1, 7}
}

// reach is the first day the digest reads: the 30 days of MAU, or its oldest cohort.
func (s period) reach() time.Time {
	first := s.to.AddDate(0, 0, -30)
	_, offs := s.cohorts()
	if c := s.back(offs[len(offs)-1]).from; c.Before(first) {
		first = c
	}
	return first
}

func (s period) end() string { return s.to.Format(DayLayout) }

// String is 10.11, or 09.11–15.11.
func (s period) String() string {
	if s.kind == config.DigestDay {
		return s.to.Format("02.01")
	}
	return s.from.Format("02.01") + "–" + s.to.Format("02.01")
}

// over is the part of the days of a period together, nil when none of them has a rollup. Of the
// counts it keeps what a digest reads: the dimensions of an event only for client errors, and no
// median of the sessions, as medians of days do not add up.
func (v *digestView) over(s period) *Part {
	if s.kind == config.DigestDay {
		return v.day(s.end())
	}
	var sum *Part
	for _, d := range days(s.from, s.to) {
		if r := v.day(d); r != nil {
			if sum == nil {
				sum = newPart()
			}
			sum.merge(r)
		}
	}
	return sum
}

// merge adds the counts of another day; o may be shared (the rollup cache) and is not changed.
func (p *Part) merge(o *Part) {
	p.Active.Or(o.Active)
	p.First.Or(o.First)
	p.ActiveBy.merge(o.ActiveBy)
	for e, a := range o.Events {
		sum := p.Events[e]
		if sum == nil {
			sum = &EventAgg{By: Dims{}}
			p.Events[e] = sum
		}
		sum.merge(&a.Cell)
		if e == EventClientError {
			sum.By.merge(a.By)
		}
	}
	if s := o.Sessions; s != nil {
		p.Sessions.N += s.N
		p.Sessions.Ended += s.Ended
		p.Sessions.DurTotal += s.DurTotal
	}
	for _, k := range []string{KindInstall, KindReinstall, KindFirstVisit} {
		a := o.Installs.Get(k)
		if a.N == 0 {
			continue
		}
		sum := p.Installs.kind(k)
		if *sum == nil {
			*sum = &InstallAgg{By: Dims{}}
		}
		(*sum).merge(&a.Cell)
		(*sum).By.merge(a.By)
	}
}

func (c *Cell) merge(o *Cell) {
	c.N += o.N
	if c.U == nil {
		c.U = newBitmap()
	}
	c.U.Or(o.U)
}

func (d Dims) merge(o Dims) {
	for dim, vals := range o {
		if d[dim] == nil {
			d[dim] = map[string]*Cell{}
		}
		for v, c := range vals {
			if d[dim][v] == nil {
				d[dim][v] = &Cell{}
			}
			d[dim][v].merge(c)
		}
	}
}
