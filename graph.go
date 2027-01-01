package main

// Graph is the authoritative state-machine topology derived from steps, next(), and declared limits.
type Graph struct {
	Nodes []Node `json:"nodes"`
	Edges []Edge `json:"edges"`
}

// Node describes one state, off-graph step, or terminal exit in the pipeline.
type Node struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Kind     string   `json:"kind"` // "code" | "agent" | "offgraph"
	Role     string   `json:"role,omitempty"`
	Entry    bool     `json:"entry,omitempty"`
	Schema   string   `json:"schema,omitempty"`
	Model    string   `json:"model,omitempty"`
	Edit     bool     `json:"edit,omitempty"`
	Effects  []string `json:"effects,omitempty"`
	Outcomes []string `json:"outcomes,omitempty"`
}

// Edge is one transition of the state machine, derived from next() itself so the picture
// cannot drift from the code.
type Edge struct {
	From  string `json:"from"`
	Out   string `json:"out"`
	To    string `json:"to"`
	Exit  bool   `json:"exit"`
	Limit bool   `json:"limit,omitempty"` // only taken once a retry/plan/execute limit is reached
}

var stepEffects = map[string][]string{
	"prepare":     {"git worktree/symlinks", "reads issue metadata", "base checks"},
	"plan":        {"pi agent session"},
	"investigate": {"pi agent session"},
	"execute":     {"pi agent session", "may edit worktree"},
	"check":       {"runs configured checks", "stages diff for review"},
	"review":      {"pi agent session"},
	"publish":     {"push/PR/merge (policy-dependent)"},
	"summarize":   {"pi agent session"},
	"diagnose":    {"pi agent session"},
	"resolve":     {"pi agent session", "may edit worktree"},
	"distill":     {"pi agent session", "curated evidence bundle"},
}

var offgraphOKTarget = map[State]string{
	Summarize: "summarized",
	Diagnose:  "diagnosed",
	Resolve:   "resolved",
	Distill:   "distilled",
}

func nodeForStep(s State) Node {
	st := steps[s]
	kind := "code"
	if s >= numStates {
		kind = "offgraph"
	} else if st.Role != "" {
		kind = "agent"
	}
	outs := make([]string, 0, len(st.Outs))
	for _, o := range st.Outs {
		outs = append(outs, o.String())
	}
	var effects []string
	if eff := stepEffects[st.Name]; len(eff) > 0 {
		effects = append([]string(nil), eff...)
	}
	return Node{
		ID:       st.Name,
		Name:     st.Name,
		Kind:     kind,
		Role:     st.Role,
		Entry:    s == Prepare,
		Schema:   st.Schema,
		Model:    st.Model,
		Edit:     st.Edit,
		Effects:  effects,
		Outcomes: outs,
	}
}

func edgeFromNext(s State, o Out, v [numStates]int, limit bool) (e Edge, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	n := next(s, o, v)
	e = Edge{From: s.String(), Out: o.String(), Limit: limit}
	if n.Exit != "" {
		e.To, e.Exit = string(n.Exit), true
	} else {
		e.To = n.State.String()
	}
	return e, true
}

func edgeKey(e Edge) string {
	exitFlag := "0"
	if e.Exit {
		exitFlag = "1"
	}
	limitFlag := "0"
	if e.Limit {
		limitFlag = "1"
	}
	return e.From + "|" + e.Out + "|" + e.To + "|" + exitFlag + "|" + limitFlag
}

func offgraphEdge(s State, o Out) Edge {
	to := string(Errored)
	switch o {
	case Ok:
		if t := offgraphOKTarget[s]; t != "" {
			to = t
		} else {
			to = s.String() + "-ok"
		}
	case Cancelled:
		to = string(Stopped)
	case Timeout, OverBudget, Blocked:
		to = string(GaveUp)
	case Invalid:
		to = string(Errored)
	}
	return Edge{From: s.String(), Out: o.String(), To: to, Exit: true}
}

// graph returns the authoritative Nodes and Edges of the state machine.
func graph() Graph {
	g := Graph{}
	nodeSeen := map[string]bool{}
	addNode := func(n Node) {
		if n.ID == "" || nodeSeen[n.ID] {
			return
		}
		nodeSeen[n.ID] = true
		g.Nodes = append(g.Nodes, n)
	}

	for s := State(0); s < numSteps; s++ {
		addNode(nodeForStep(s))
	}

	edgeSeen := map[string]bool{}
	addEdge := func(e Edge) {
		k := edgeKey(e)
		if edgeSeen[k] {
			return
		}
		edgeSeen[k] = true
		g.Edges = append(g.Edges, e)
		if e.Exit {
			addNode(Node{ID: e.To, Name: e.To, Kind: "offgraph"})
		}
	}

	var vZero [numStates]int
	for s := State(0); s < numStates; s++ {
		for _, o := range steps[s].Outs {
			base, ok := edgeFromNext(s, o, vZero, false)
			if ok {
				addEdge(base)
			}
			var limitVecs [][numStates]int
			if o == Invalid {
				var v [numStates]int
				v[s] = maxInvalid
				limitVecs = append(limitVecs, v)
			}
			if s == Execute && o == Blocked {
				var v [numStates]int
				v[Plan] = maxPlan
				limitVecs = append(limitVecs, v)
			}
			if (s == Check || s == Review) && o == Fail {
				var v [numStates]int
				v[Execute] = maxExecute
				limitVecs = append(limitVecs, v)
			}
			for _, lv := range limitVecs {
				le, lok := edgeFromNext(s, o, lv, true)
				if !lok {
					continue
				}
				if ok && le.To == base.To && le.Exit == base.Exit {
					continue
				}
				addEdge(le)
			}
		}
	}

	for s := numStates; s < numSteps; s++ {
		for _, o := range steps[s].Outs {
			addEdge(offgraphEdge(s, o))
		}
	}

	for _, ex := range []Exit{Ready, GaveUp, Errored, SplitExit, Escalated, Stopped} {
		addNode(Node{ID: string(ex), Name: string(ex), Kind: "offgraph"})
	}
	return g
}

func edges() []Edge {
	return graph().Edges
}
