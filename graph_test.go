package main

import (
	"reflect"
	"testing"
)

func TestGraphNodesComplete(t *testing.T) {
	g := graph()
	byID := map[string]Node{}
	for _, n := range g.Nodes {
		if n.ID == "" {
			t.Fatal("node with empty ID")
		}
		if _, dup := byID[n.ID]; dup {
			t.Fatalf("duplicate node ID %q", n.ID)
		}
		byID[n.ID] = n
	}

	wantKinds := map[string]string{
		"prepare":     "code",
		"plan":        "agent",
		"investigate": "agent",
		"execute":     "agent",
		"check":       "code",
		"review":      "agent",
		"publish":     "code",
		"summarize":   "offgraph",
		"diagnose":    "offgraph",
		"resolve":     "offgraph",
		"distill":     "offgraph",
	}
	for s := State(0); s < numSteps; s++ {
		name := steps[s].Name
		n, ok := byID[name]
		if !ok {
			t.Fatalf("missing node for step %q", name)
		}
		if n.Kind != wantKinds[name] {
			t.Errorf("node %q kind = %q, want %q", name, n.Kind, wantKinds[name])
		}
		if n.Entry != (s == Prepare) {
			t.Errorf("node %q entry = %v, want %v", name, n.Entry, s == Prepare)
		}
		if n.Role != steps[s].Role || n.Schema != steps[s].Schema || n.Model != steps[s].Model || n.Edit != steps[s].Edit {
			t.Errorf("node %q metadata mismatch: got (%q,%q,%v), want (%q,%q,%v)", name, n.Role, n.Model, n.Edit, steps[s].Role, steps[s].Model, steps[s].Edit)
		}
		if len(n.Outcomes) != len(steps[s].Outs) {
			t.Errorf("node %q outcomes len = %d, want %d", name, len(n.Outcomes), len(steps[s].Outs))
		}
	}

	for _, e := range g.Edges {
		if _, ok := byID[e.From]; !ok {
			t.Errorf("edge %+v has unknown From node", e)
		}
		if _, ok := byID[e.To]; !ok {
			t.Errorf("edge %+v has unknown To node", e)
		}
	}
}

func TestGraphEdgesIncludeSelfLoopsAndLimits(t *testing.T) {
	g := graph()
	hasEdge := func(from, out, to string, exit, limit bool) bool {
		for _, e := range g.Edges {
			if e.From == from && e.Out == out && e.To == to && e.Exit == exit && e.Limit == limit {
				return true
			}
		}
		return false
	}

	cases := []struct {
		name  string
		from  string
		out   string
		to    string
		exit  bool
		limit bool
	}{
		{"investigate more self-loop", "investigate", "more", "investigate", false, false},
		{"plan invalid retry self-loop", "plan", "invalid", "plan", false, false},
		{"plan invalid limit", "plan", "invalid", "errored", true, true},
		{"execute blocked replan", "execute", "blocked", "plan", false, false},
		{"execute blocked limit", "execute", "blocked", "gave-up", true, true},
		{"check fail fix", "check", "fail", "execute", false, false},
		{"check fail limit", "check", "fail", "gave-up", true, true},
		{"review fail fix", "review", "fail", "execute", false, false},
		{"review fail limit", "review", "fail", "gave-up", true, true},
		{"publish re-review", "publish", "re-review", "check", false, false},
		{"summarize ok offgraph", "summarize", "ok", "summarized", true, false},
		{"diagnose ok offgraph", "diagnose", "ok", "diagnosed", true, false},
		{"resolve ok offgraph", "resolve", "ok", "resolved", true, false},
		{"distill ok offgraph", "distill", "ok", "distilled", true, false},
	}
	for _, tc := range cases {
		if !hasEdge(tc.from, tc.out, tc.to, tc.exit, tc.limit) {
			t.Errorf("missing expected edge (%s): from=%s out=%s to=%s exit=%v limit=%v", tc.name, tc.from, tc.out, tc.to, tc.exit, tc.limit)
		}
	}
	for _, n := range g.Nodes {
		if n.ID == "distill" && len(n.Effects) == 0 {
			t.Errorf("distill node missing effects")
		}
	}
}

func TestGraphDeterministicAndDeduped(t *testing.T) {
	g1 := graph()
	g2 := graph()
	if !reflect.DeepEqual(g1, g2) {
		t.Fatal("graph() is not deterministic")
	}
	seen := map[string]bool{}
	for _, e := range g1.Edges {
		k := edgeKey(e)
		if seen[k] {
			t.Fatalf("duplicate edge key %q", k)
		}
		seen[k] = true
	}
}

func TestGraphMatchesNext(t *testing.T) {
	g := graph()
	type triple struct {
		from, out, to string
		exit          bool
	}
	have := map[triple]bool{}
	for _, e := range g.Edges {
		have[triple{e.From, e.Out, e.To, e.Exit}] = true
	}
	for s := State(0); s < numStates; s++ {
		for _, o := range steps[s].Outs {
			for _, vVal := range []int{0, 1, maxInvalid, maxPlan, maxExecute} {
				var v [numStates]int
				v[s] = vVal
				v[Plan] = vVal
				v[Execute] = vVal
				n := next(s, o, v)
				want := triple{from: s.String(), out: o.String()}
				if n.Exit != "" {
					want.to, want.exit = string(n.Exit), true
				} else {
					want.to = n.State.String()
				}
				if !have[want] {
					t.Errorf("next(%s, %s, v=%d) -> %+v not represented in graph()", s, o, vVal, want)
				}
			}
		}
	}
}
