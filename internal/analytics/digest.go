package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/veksa/clowdr/internal/config"
	"html"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/veksa/clowdr/internal/logs"
	"github.com/veksa/clowdr/internal/metric"
)

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// minShareBase is the smallest base a share is printed for; below it only the numbers are.
const minShareBase = 20

// SendDigest builds the digest of the day, week or month that has the day in it and sends it to the
// project's Telegram chat.
func (p *Project) SendDigest(ctx context.Context, kind, day string) error {
	tg := p.telegram()
	if tg == nil {
		return errors.New("telegram-token and telegram-chat are not set (clowctl analytics secret set)")
	}
	text, err := p.Digest(kind, day)
	if err != nil {
		return err
	}
	if text == "" {
		return nil
	}
	return tg.Deliver(ctx, text)
}

// Digest is the text of the digest of the day, week or month that has the day in it (Telegram HTML);
// "" when there is nothing to say.
func (p *Project) Digest(kind, day string) (string, error) {
	cfg := p.Config()
	if cfg == nil {
		cfg = &config.AnalyticsConf{} // a dry run before deploy.yml has the block: the defaults
	}
	if !slices.Contains(config.DigestKinds, kind) {
		return "", fmt.Errorf("bad period %q: day, week or month", kind)
	}
	d, err := time.Parse(DayLayout, day)
	if err != nil {
		return "", fmt.Errorf("bad day %q", day)
	}
	s := periodOf(kind, d)
	lang := p.lang()
	l := labels(lang)
	p.ensureRollups(days(s.reach(), s.to))
	var lines []string
	lines = append(lines, fmt.Sprintf("ℹ️ <b>%s %s %s %s</b> (UTC)", l["digest"], html.EscapeString(p.displayName()), l["for_"+kind], s))
	body := p.eventLines(s, l)
	if cfg.Digest != nil && cfg.Digest.Access {
		body = append(body, p.accessLines(s, l)...)
	}
	if len(body) == 0 {
		body = append(body, l["no_data"])
	}
	lines = append(lines, body...)
	if w := p.warnings(s, l); w != "" {
		lines = append(lines, "⚠️ "+w)
	}
	return strings.Join(lines, "\n"), nil
}

func code(s string) string { return "<code>" + s + "</code>" }

// share prints n of base as a percentage, or nothing when the base is small.
func share(n, base int) string {
	if base < minShareBase || base == 0 {
		return ""
	}
	return fmt.Sprintf("%.0f%%", 100*float64(n)/float64(base))
}

// digestView is what the digest counts: the product's part of each day when analytics.apps is
// set, every app's otherwise.
type digestView struct {
	p   *Project
	cat string
	q   *qctx
}

func (v *digestView) part(dr *DayRollup) *Part {
	if dr == nil {
		return nil
	}
	if v.cat == "" {
		return &dr.Part
	}
	if c := dr.Cat(v.cat); c != nil {
		return &c.Part
	}
	return newPart()
}

func (v *digestView) day(day string) *Part { return v.part(v.p.day(day)) }

// pfLabels name the platforms in the digest.
var pfLabels = map[string]string{"ios": "iOS", "android": "Android", "ipados": "iPadOS", "tvos": "tvOS",
	"watchos": "watchOS", "visionos": "visionOS", "macos": "macOS", "windows": "Windows", "linux": "Linux",
	"wearos": "Wear OS", "androidtv": "Android TV"}

func pfLabel(pf string) string {
	if l, ok := pfLabels[pf]; ok {
		return l
	}
	return pf
}

// platforms are the platforms of a cell map by their actors, largest first, without the server's
// own records (they say nothing of a device).
func platforms(m map[string]*Cell) []string {
	vals := map[string]int{}
	for pf, c := range m {
		if pf == "" || pf == "server" || pf == OtherValue {
			continue
		}
		if n := c.U.Card(); n > 0 {
			vals[pf] = n
		}
	}
	return topKeys(vals, len(vals))
}

// shareOrCount is n of base as a share, or "n/base" when the base is too small for one.
func shareOrCount(n, base int) string {
	if s := share(n, base); s != "" {
		return s
	}
	return fmt.Sprintf("%d/%d", n, base)
}

func (p *Project) eventLines(s period, l map[string]string) []string {
	d := s.to
	v := &digestView{p: p}
	cats := newCategories(p.Config())
	v.q = &qctx{p: p, now: d.Add(48 * time.Hour), cats: cats}
	if cats != nil {
		v.cat, v.q.cat = config.CategoryProduct, config.CategoryProduct
		p.staleCats(days(s.reach(), d))
	}
	r := v.over(s)
	if r == nil {
		return nil
	}
	t := digestText{v: v, s: s, r: r, l: l, active: r.Active.Card()}
	var out []string
	for _, line := range []string{t.activeLine(), t.newLine(), t.installsLine(), t.retentionLine(), t.moneyLine(),
		t.keyLine(), t.sessionsLine(), versionsLine(r, l), t.appsLine()} {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// digestText writes the lines of a digest out of what its period counted; a line with nothing to
// say is "".
type digestText struct {
	v      *digestView
	s      period
	r      *Part
	l      map[string]string
	active int
}

// activeLine is the active people, by platform when there are several, with the longer periods they
// belong to.
func (t digestText) activeLine() string {
	if t.active == 0 {
		return ""
	}
	d := t.s.to
	line := fmt.Sprintf("%s: %s", t.l["active"], code(actives[t.s.kind]+" "+thousands(t.active)))
	if pfs := platforms(t.r.ActiveBy["pf"]); len(pfs) > 1 {
		var parts []string
		for _, pf := range pfs {
			parts = append(parts, pfLabel(pf)+" "+thousands(t.r.ActiveBy["pf"][pf].U.Card()))
		}
		line += " (" + html.EscapeString(strings.Join(parts, " · ")) + ")"
	}
	if t.s.kind == config.DigestDay {
		line += " · " + code("WAU "+thousands(t.v.q.periodSet("any", d.AddDate(0, 0, -6), d).Card()))
	}
	if t.s.kind != config.DigestMonth {
		line += " · " + code("MAU "+thousands(t.v.q.periodSet("any", d.AddDate(0, 0, -29), d).Card()))
	}
	return line + t.v.compared(t.s, t.active, t.l)
}

// newLine is who came for the first time: installs, first visits, sign-ups.
func (t digestText) newLine() string {
	var news []string
	add := func(label string, n int) {
		if n > 0 {
			news = append(news, t.l[label]+" "+code(thousands(n)))
		}
	}
	add("installs", t.r.Installs.Get(KindInstall).N)
	add("reinstalls", t.r.Installs.Get(KindReinstall).N)
	add("first_visit", t.r.Installs.Get(KindFirstVisit).N)
	add("signups", t.count("user_signed_up"))
	if len(news) == 0 {
		return ""
	}
	return t.l["new"] + ": " + strings.Join(news, " · ")
}

// installsLine is where the installs came from: platforms, sources, countries.
func (t digestText) installsLine() string {
	if t.r.Installs == nil {
		return ""
	}
	pf, src, cc := counter{}, counter{}, counter{}
	for _, k := range []string{KindInstall, KindReinstall} {
		agg := t.r.Installs.Get(k)
		for v, c := range agg.By["pf"] {
			pf.addN(pfLabel(v), c.N)
		}
		for v, c := range agg.By["source"] {
			src.addN(shortSource(v), c.N)
		}
		for v, c := range agg.By["cc"] {
			cc.addN(v, c.N)
		}
	}
	var parts []string
	for _, c := range []counter{pf, src, cc} {
		if s := c.top(3, t.l["more"]); s != "" {
			parts = append(parts, code(s))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return t.l["installs_line"] + ": " + strings.Join(parts, " | ")
}

// retentionLine is how many of those who came in earlier periods were active in this one.
func (t digestText) retentionLine() string {
	var ret []string
	letter, offs := t.s.cohorts()
	for _, off := range offs {
		cs := t.s.back(off)
		cr := t.v.over(cs)
		if cr == nil || cr.First.Card() == 0 {
			continue
		}
		base := cr.First.Card()
		back := and(cr.First, t.r.Active).Card()
		item := fmt.Sprintf("%s%d %s %s: %s (%s %d", letter, off, t.l["cohort"], cs, code(shareOrCount(back, base)), t.l["of"], base)
		if parts := t.returnedBy(cr); len(parts) > 0 {
			item += "; " + html.EscapeString(strings.Join(parts, " · "))
		}
		ret = append(ret, item+")")
	}
	if len(ret) == 0 {
		return ""
	}
	return t.l["retention"] + " " + strings.Join(ret, " · ")
}

// returnedBy is the share of a cohort that came back, by platform when it has several.
func (t digestText) returnedBy(cohort *Part) []string {
	pfs := platforms(cohort.ActiveBy["pf"])
	if len(pfs) < 2 {
		return nil
	}
	var parts []string
	for _, pf := range pfs {
		g := and(cohort.First, cohort.ActiveBy["pf"][pf].U)
		if g.Card() == 0 {
			continue
		}
		parts = append(parts, pfLabel(pf)+" "+shareOrCount(and(g, t.r.Active).Card(), g.Card()))
	}
	return parts
}

// count is how often an event came.
func (t digestText) count(event string) int {
	if a := t.r.Events[event]; a != nil {
		return a.N
	}
	return 0
}

// moneyLine is purchases and what became of the subscriptions.
func (t digestText) moneyLine() string {
	buys, started, renewed := t.count("purchase_completed"), t.count("subscription_started"), t.count("subscription_renewed")
	canceled, refunded := t.count("subscription_canceled"), t.count("subscription_refunded")+t.count("purchase_refunded")
	if buys+started+renewed+canceled+refunded == 0 {
		return ""
	}
	l := t.l
	return fmt.Sprintf("%s: %s %s · %s +%s / %s %s / %s %s / %s %s", l["money"], l["purchases"], code(thousands(buys)),
		l["subs"], code(thousands(started)), l["renewed"], code(thousands(renewed)), l["canceled"], code(thousands(canceled)), l["refunds"], code(thousands(refunded)))
}

// keyLine is the key events of deploy.yml.
func (t digestText) keyLine() string {
	cfg := t.v.p.Config()
	if cfg == nil || cfg.Digest == nil {
		return ""
	}
	var parts []string
	for _, e := range cfg.Digest.KeyEvents {
		if a := t.r.Events[e]; a != nil && a.N > 0 {
			parts = append(parts, fmt.Sprintf("%s %s (%s %s)", html.EscapeString(e), code(thousands(a.N)), thousands(a.U.Card()), t.l["people"]))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return t.l["key"] + ": " + strings.Join(parts, " · ")
}

// sessionsLine is the sessions, how long they were and how many people had no crash.
func (t digestText) sessionsLine() string {
	ss, l := t.r.Sessions, t.l
	if ss == nil || ss.N == 0 {
		return ""
	}
	line := fmt.Sprintf("%s: %s", l["sessions"], code(thousands(ss.N)))
	if ss.Ended > 0 {
		what, ms := l["median"], ss.DurP50
		if t.s.kind != config.DigestDay {
			what, ms = l["mean"], ss.DurTotal/int64(ss.Ended)
		}
		line += fmt.Sprintf(", %s %s", what, code(fmt.Sprintf("%.0f %s", float64(ms)/60000, l["min"])))
	}
	// A product that never reported a crash may have no reporter: nothing is said of it.
	var cat Catalog
	t.v.p.state.GetMeta("catalog", &cat)
	if cat.Events[EventClientError] != nil && t.active >= minShareBase {
		free := t.active - t.crashed()
		line += fmt.Sprintf(" · %s %s %s", l["crash_free"], code(fmt.Sprintf("%.1f%%", 100*float64(free)/float64(t.active))), l["users"])
	}
	return line
}

// crashed is how many of the active people had a fatal error.
func (t digestText) crashed() int {
	e := t.r.Events[EventClientError]
	if e == nil {
		return 0
	}
	n := 0
	for _, fatal := range []string{"1", "true"} {
		if c := e.By["fatal"][fatal]; c != nil {
			n += and(c.U, t.r.Active).Card()
		}
	}
	return n
}

// appsLine is the landing beside the product, or the hint that nothing tells them apart.
func (t digestText) appsLine() string {
	if t.v.q.cats != nil {
		return siteLine(t.v, t.s, t.l)
	}
	if apps := platforms(t.r.ActiveBy["app"]); len(apps) > 1 {
		return "💡 " + fmt.Sprintf(t.l["no_apps"], html.EscapeString(strings.Join(apps, ", ")))
	}
	return ""
}

// actives names the active people of a period.
var actives = map[string]string{config.DigestDay: "DAU", config.DigestWeek: "WAU", config.DigestMonth: "MAU"}

// compared sets the active people of a day against the mean of the seven days before, and those of
// a week or a month against the one before, with the mean of its days.
func (v *digestView) compared(s period, active int, l map[string]string) string {
	mean := func(from, to time.Time) (float64, bool) {
		sum, n := 0, 0
		for _, d := range days(from, to) {
			if r := v.day(d); r != nil {
				sum += r.Active.Card()
				n++
			}
		}
		return float64(sum) / float64(max(n, 1)), n > 0
	}
	var out, name string
	var base float64
	if s.kind == config.DigestDay {
		m, ok := mean(s.to.AddDate(0, 0, -7), s.to.AddDate(0, 0, -1))
		if !ok {
			return ""
		}
		name, base = l["avg7"], m
	} else {
		dau, _ := mean(s.from, s.to)
		out = fmt.Sprintf(" · %s %s", l["avg_dau"], thousands(int(dau+0.5)))
		prev := v.over(s.back(1))
		if prev == nil {
			return out
		}
		name, base = l["prev_"+s.kind], float64(prev.Active.Card())
	}
	out += fmt.Sprintf(" · %s %s", name, thousands(int(base+0.5)))
	if base >= minShareBase {
		out += fmt.Sprintf(" (%+.0f%%)", 100*(float64(active)-base)/base)
	}
	return out
}

// versionsLine is the versions of the period's actors per platform (iOS and Android ship
// different ones): the two largest and the rest as older. Who updated within a week or a month is
// under both versions. Rollups from before pf_av have the
// versions of all platforms together.
func versionsLine(r *Part, l map[string]string) string {
	byPF := map[string]map[string]int{}
	for pv, c := range r.ActiveBy[PFAV] {
		pf, av, ok := strings.Cut(pv, " ")
		if !ok || pf == "server" {
			continue
		}
		if byPF[pf] == nil {
			byPF[pf] = map[string]int{}
		}
		byPF[pf][av] = c.U.Card()
	}
	if len(byPF) == 0 {
		if av := r.ActiveBy["av"]; len(av) > 0 {
			byPF[""] = map[string]int{}
			for v, c := range av {
				byPF[""][v] = c.U.Card()
			}
		}
	}
	tot := map[string]int{}
	for pf, vals := range byPF {
		for _, n := range vals {
			tot[pf] += n
		}
	}
	var groups []string
	for _, pf := range topKeys(tot, len(tot)) {
		vals, total := byPF[pf], tot[pf]
		if total < minShareBase {
			continue // too few for shares
		}
		var parts []string
		rest := total
		for _, v := range topKeys(vals, 2) {
			parts = append(parts, fmt.Sprintf("%s %s", v, share(vals[v], total)))
			rest -= vals[v]
		}
		if rest > 0 {
			parts = append(parts, fmt.Sprintf("%s %s", l["older"], share(rest, total)))
		}
		g := strings.Join(parts, " · ")
		if pf != "" {
			g = pfLabel(pf) + " " + g
		}
		groups = append(groups, html.EscapeString(g))
	}
	if len(groups) == 0 {
		return ""
	}
	return l["versions"] + ": " + code(strings.Join(groups, " | "))
}

// siteLine is the site's visitors of the period, how many were new, and how many of them were
// active in the product within 30 days (counted only when a visitor and a product user are the
// same actor: a device signed in on both, or one device id across them).
func siteLine(v *digestView, s period, l map[string]string) string {
	site := (&digestView{p: v.p, cat: config.CategorySite}).over(s)
	if site == nil || site.Active.Card() == 0 {
		return ""
	}
	line := fmt.Sprintf("%s: %s %s (%s %s)", l["site"], l["visitors"], code(thousands(site.Active.Card())), l["new_l"], thousands(site.First.Card()))
	if a := site.Installs.Get(KindFirstVisit).N; a > 0 && a != site.First.Card() {
		line += fmt.Sprintf(" · %s %s", l["first_visit"], thousands(a))
	}
	inProduct := and(site.Active, v.q.periodSet("any", s.to.AddDate(0, 0, -29), s.to)).Card()
	line += fmt.Sprintf(" · %s %s", l["site_in_product"], code(thousands(inProduct)))
	return line
}

// warnings is the ⚠️ line: archive days not uploaded for two days, and what the server dropped.
func (p *Project) warnings(s period, l map[string]string) string {
	var parts []string
	if cfg := p.Config(); cfg != nil && cfg.ArchiveOn() {
		a := p.archiveState()
		ws := p.WindowStart().Format(DayLayout)
		d := s.to
		var missing []string
		for i := 7; i >= 1; i-- {
			md := d.AddDate(0, 0, -i).Format(DayLayout)
			if md < ws {
				continue
			}
			if _, ok := a.Raw[md]; !ok {
				missing = append(missing, dayTime(md).Format("02.01"))
			}
		}
		switch len(missing) {
		case 0:
		case 1:
			parts = append(parts, fmt.Sprintf(l["archive_missing"], missing[0]))
		default:
			parts = append(parts, fmt.Sprintf(l["archive_missing_n"], len(missing), missing[0]))
		}
	}
	if cats := newCategories(p.Config()); cats != nil {
		var stale []string
		for _, sd := range days(s.reach(), s.to) {
			if r := p.day(sd); r != nil && r.CatsKey != cats.Key() {
				stale = append(stale, sd)
			}
		}
		if len(stale) > 0 {
			parts = append(parts, fmt.Sprintf(l["stale_cats"], len(stale), stale[0]))
		}
	}
	if dropped := p.Dropped(s.from, s.to.AddDate(0, 0, 1)); len(dropped) > 0 {
		keys := make([]string, 0, len(dropped))
		for k := range dropped {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var ds []string
		for _, k := range keys {
			ds = append(ds, fmt.Sprintf("%s %d", html.EscapeString(k), int(dropped[k])))
		}
		parts = append(parts, l["dropped"]+": "+strings.Join(ds, ", "))
	}
	return strings.Join(parts, " · ")
}

// DroppedMetric is the counter the server-side package writes for events it refused.
const DroppedMetric = "analytics_dropped_total"

// Dropped sums the server's dropped counters by reason over [from, to).
func (p *Project) Dropped(from, to time.Time) map[string]float64 {
	out := map[string]float64{}
	if p.m.Logs == nil {
		return out
	}
	svcs, _ := p.m.Logs.Streams(p.name, logs.KindMetric)
	for _, svc := range svcs {
		k := logs.Key{Project: p.name, Kind: logs.KindMetric, Name: svc}
		p.m.Logs.Read(k, logs.Query{Since: from, Until: to, Contains: DroppedMetric}, func(l logs.Line) {
			pt, ok := metric.Parse(l.L)
			if !ok || pt.Name != DroppedMetric || pt.Kind != metric.Counter {
				return
			}
			if t := pt.Time(); t.Before(from) || !t.Before(to) {
				return
			}
			reason := pt.Labels["reason"]
			if reason == "" {
				reason = "unknown"
			}
			out[reason] += pt.Value
		})
	}
	for k, v := range out {
		if v == 0 {
			delete(out, k)
		}
	}
	return out
}

// ─── Access log digest (sites without events) ────────────────────────────────

var (
	botUA      = regexp.MustCompile(`(?i)bot|crawl|spider|slurp|curl|wget|python|go-http|headless|preview|monitor|scan|fetch|http-client|java/|okhttp|axios|node-fetch|lighthouse|pingdom|uptime`)
	staticExts = map[string]bool{".js": true, ".css": true, ".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true,
		".ico": true, ".webp": true, ".avif": true, ".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".map": true,
		".json": true, ".xml": true, ".txt": true, ".webmanifest": true, ".mp4": true, ".webm": true, ".mp3": true, ".pdf": true, ".zip": true, ".wasm": true}
)

type accessEntry struct {
	Host   string `json:"host"`
	Method string `json:"method"`
	URI    string `json:"uri"`
	Status int    `json:"status"`
	Ref    string `json:"ref"`
	UA     string `json:"ua"`
	IP     string `json:"ip"`
}

// AccessSummary is a time of a site from the access log: page views of people, roughly how many
// people (distinct address and browser, counted in memory and not kept), top pages and referrers.
type AccessSummary struct {
	Views     int
	Visitors  int
	Pages     counter
	Referrers counter
}

// Access summarises the access log of [from, to), as far back as the log is kept.
func (p *Project) Access(from, to time.Time) AccessSummary {
	s := AccessSummary{Pages: counter{}, Referrers: counter{}}
	if p.m.Logs == nil {
		return s
	}
	visitors := map[string]bool{}
	hosts := map[string]bool{}
	p.m.Logs.Read(logs.Key{Project: p.name, Kind: logs.KindAccess, Name: "_"}, logs.Query{Since: from, Until: to}, func(l logs.Line) {
		if l.Time().Before(from) || !l.Time().Before(to) {
			return
		}
		var e accessEntry
		if json.Unmarshal([]byte(l.L), &e) != nil {
			return
		}
		// A redirect is not a view: the page it leads to is logged on its own (a trailing slash, an
		// alias domain). 304 is: the browser revalidated a page it shows.
		if e.Method != "GET" || (e.Status < 200 || e.Status >= 300) && e.Status != 304 || botUA.MatchString(e.UA) || e.UA == "" {
			return
		}
		pth, _, _ := strings.Cut(e.URI, "?")
		if ext := strings.ToLower(path.Ext(pth)); ext != "" && ext != ".html" && ext != ".htm" || staticExts[strings.ToLower(path.Ext(pth))] {
			return
		}
		if strings.HasPrefix(pth, "/_next/") || strings.HasPrefix(pth, "/api/") {
			return
		}
		hosts[strings.ToLower(e.Host)] = true
		s.Views++
		visitors[e.IP+"\x00"+e.UA] = true
		s.Pages.add(pth)
		if u, err := url.Parse(e.Ref); err == nil && u.Host != "" {
			s.Referrers.add(strings.TrimPrefix(strings.ToLower(u.Host), "www."))
		}
	})
	for h := range hosts { // a click inside the site is not a referrer
		delete(s.Referrers, strings.TrimPrefix(h, "www."))
	}
	s.Visitors = len(visitors)
	return s
}

func (p *Project) accessLines(of period, l map[string]string) []string {
	s := p.Access(of.from, of.to.AddDate(0, 0, 1))
	if s.Views == 0 {
		return nil
	}
	out := []string{fmt.Sprintf("%s: %s · %s ≈%s", l["views"], code(thousands(s.Views)), l["visitors"], code(thousands(s.Visitors)))}
	if t := s.Pages.top(5, l["more"]); t != "" {
		out = append(out, l["pages"]+": "+code(t))
	}
	if t := s.Referrers.top(5, l["more"]); t != "" {
		out = append(out, l["referrers"]+": "+code(t))
	}
	return out
}
