package render

import (
	"fmt"
	"strings"
	"text/template"
	"text/template/parse"
)

// execute parses src as a text/template named name and executes it with
// data. A template that calls itself is refused (refuseRecursion).
// Rendering is not bounded in time or memory: templates are approved by
// the user (or are the user's own files), so a template that loops or
// grows without end only harms the user who approved it.
func execute(name, src string, data any) (string, error) {
	t, err := template.New(name).Option("missingkey=error").Parse(src)
	if err != nil {
		return "", fmt.Errorf("parse %q: %w", name, err)
	}
	if err := refuseRecursion(t); err != nil {
		return "", fmt.Errorf("parse %q: %w", name, err)
	}
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		return "", fmt.Errorf("execute %q: %w", name, err)
	}
	return b.String(), nil
}

// refuseRecursion refuses a template that calls itself, directly or
// through others. A deep recursion runs to text/template's depth limit
// (100000 frames) and then unwinds its error one deferred recover per
// frame, which is slow; without recursion the nesting is bounded
// by the template's own text.
func refuseRecursion(t *template.Template) error {
	calls := map[string][]string{}
	for _, tt := range t.Templates() {
		if tt.Tree != nil {
			collectCalls(tt.Tree.Root, func(name string) { calls[tt.Name()] = append(calls[tt.Name()], name) })
		}
	}
	// A name absent from state has not been visited.
	const (
		visiting = iota + 1
		done
	)
	state := map[string]int{}
	var visit func(name string) error
	visit = func(name string) error {
		switch state[name] {
		case visiting:
			return fmt.Errorf("template %q calls itself", name)
		case done:
			return nil
		}
		state[name] = visiting
		for _, callee := range calls[name] {
			if err := visit(callee); err != nil {
				return err
			}
		}
		state[name] = done
		return nil
	}
	for name := range calls {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}

// collectCalls reports the name of every {{template}} call under n.
func collectCalls(n parse.Node, call func(string)) {
	switch x := n.(type) {
	case *parse.ListNode:
		if x == nil {
			return
		}
		for _, c := range x.Nodes {
			collectCalls(c, call)
		}
	case *parse.TemplateNode:
		call(x.Name)
	case *parse.RangeNode:
		collectCalls(x.List, call)
		collectCalls(x.ElseList, call)
	case *parse.IfNode:
		collectCalls(x.List, call)
		collectCalls(x.ElseList, call)
	case *parse.WithNode:
		collectCalls(x.List, call)
		collectCalls(x.ElseList, call)
	}
}
