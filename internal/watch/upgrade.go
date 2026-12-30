package watch

import (
	"path/filepath"
	"strings"
)

// UpgradeSessions converts schema-1 evidence in the same transaction as its manifest switch.
func (d *LiveData) UpgradeSessions(oldRoot string) {
	if d.Schema == 2 {
		return
	}
	d.qualifySources(oldRoot)
}

func (d *LiveData) qualifySources(oldRoot string) {
	abs := func(value string) string {
		if value == "" || !filepath.IsLocal(value) {
			return value
		}
		return filepath.Join(oldRoot, value)
	}
	ac := func(value string) string {
		if _, ok := acRepo(value); ok {
			return abs(value)
		}
		return value
	}
	folderGrant := d.AllRoot == ""
	if folderGrant {
		d.Reindex = map[string]bool{}
	}
	for _, entries := range [][]Entry{d.Compass, d.TrailEntries} {
		for i := range entries {
			e := &entries[i]
			if folderGrant && e.Session != "" {
				d.Reindex[e.Session] = true
			}
			e.Repo, e.Writer = abs(e.Repo), abs(e.Writer)
			if e.Kind == KindAC {
				e.Idea = ac(e.Idea)
			}
		}
	}
	versions := map[string]string{}
	for i := range d.Trail {
		v := &d.Trail[i]
		if folderGrant {
			d.Reindex[v.Session] = true
		}
		old := versionID(*v)
		v.AC, v.Repo, v.Writer = ac(v.AC), abs(v.Repo), abs(v.Writer)
		versions[old] = versionID(*v)
	}
	for id, s := range d.Stops {
		s.Repo, s.AC = abs(s.Repo), ac(s.AC)
		if v, ok := versions[s.Version]; ok {
			s.Version = v
		}
		d.Stops[id] = s
	}
	for id, c := range d.Clients {
		c.Repo, c.Pending, c.AllRoot = abs(c.Repo), ac(c.Pending), oldRoot
		for i := range c.Sources {
			c.Sources[i] = abs(c.Sources[i])
		}
		for k, w := range c.Writes {
			w.Path = ac(w.Path)
			c.Writes[k] = w
		}
		d.Clients[id] = c
	}
	for id, n := range d.Notices {
		old := n.repeatKey()
		if after, ok := strings.CutPrefix(n.Origin, "idea "+n.GoalRepo+" "); ok {
			n.Origin = "idea " + abs(n.GoalRepo) + " " + after
		}
		n.Repo, n.AC, n.GoalRepo = abs(n.Repo), ac(n.AC), abs(n.GoalRepo)
		for i := range n.Dependencies {
			r := &n.Dependencies[i]
			r.Repo = abs(r.Repo)
			if r.Kind == KindAC {
				r.Idea = ac(r.Idea)
			}
		}
		d.Notices[id] = n
		if m, ok := d.Suppressed[old]; ok {
			delete(d.Suppressed, old)
			m.KeyRoot, m.KeyGoal = "/", n.GoalRepo
			d.Suppressed[n.repeatKey()] = m
		}
	}
	for id, m := range d.Suppressed {
		if m.KeyRoot == "" {
			m.KeyRoot, m.KeyGoal = oldRoot, m.GoalRepo
		}
		m.Repo, m.GoalRepo = abs(m.Repo), abs(m.GoalRepo)
		d.Suppressed[id] = m
	}
	for i := range d.Misses {
		m := &d.Misses[i]
		m.Repo, m.Source, m.Plan = abs(m.Repo), abs(m.Source), ac(m.Plan)
	}
	// Re-read eligible transcripts from the start. The old cursor skipped outside
	// records even before its saved offset. Evidence whose transcript is gone stays.
	clear(d.Positions)
	clear(d.SourcePaths)
	clear(d.SourceHashes)
	clear(d.SourceTurns)
	clear(d.SourceDirs)
	clear(d.Follow)
	for i := range d.Sources {
		d.Sources[i] = abs(d.Sources[i])
	}
	d.Schema, d.AllRoot, d.ScopeBase = 2, oldRoot, "/"
}

// Keep only feedback whose complete set of sources fits the new individual grant.
func (d *LiveData) narrowFeedback(s Scope) {
	repo := func(p string) string {
		if !filepath.IsAbs(p) {
			return ""
		}
		return RepoOf(s.base, p)
	}
	for key, m := range d.Suppressed {
		if m.KeyRoot == "" {
			m.KeyRoot, m.KeyGoal = "/", m.GoalRepo
		}
		m.Repo, m.GoalRepo = repo(m.Repo), repo(m.GoalRepo)
		d.Suppressed[key] = m
	}
	for id, n := range d.Notices {
		if idea, ok := strings.CutPrefix(n.Origin, "idea "+n.GoalRepo+" "); ok {
			n.Origin = "idea " + repo(n.GoalRepo) + " " + idea
		}
		n.Repo, n.GoalRepo = repo(n.Repo), repo(n.GoalRepo)
		if filepath.IsAbs(n.AC) {
			if rel, e := filepath.Rel(s.base, n.AC); e == nil && filepath.IsLocal(rel) {
				n.AC = rel
			}
		}
		for i := range n.Dependencies {
			n.Dependencies[i].Repo = repo(n.Dependencies[i].Repo)
		}
		d.Notices[id] = n
	}
	for i := range d.Misses {
		d.Misses[i].Repo = repo(d.Misses[i].Repo)
		d.Misses[i].Source = repo(d.Misses[i].Source)
	}
}
