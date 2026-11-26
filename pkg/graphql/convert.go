package graphql

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"
)

// printRemoteField reconstructs a `{ field(args) { selection } }` document from
// the resolved field AST, so a stitched remote field can be forwarded upstream.
func printRemoteField(info graphql.ResolveInfo, field string) string {
	if len(info.FieldASTs) == 0 {
		return "{ " + field + " }"
	}
	node := info.FieldASTs[0]
	var b strings.Builder
	b.WriteString("{ ")
	b.WriteString(field)
	printArguments(&b, node.Arguments)
	if node.SelectionSet != nil {
		b.WriteString(" ")
		printSelection(&b, node.SelectionSet, info.Fragments)
	}
	b.WriteString(" }")
	return b.String()
}

func printArguments(b *strings.Builder, args []*ast.Argument) {
	if len(args) == 0 {
		return
	}
	b.WriteString("(")
	for i, a := range args {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(a.Name.Value)
		b.WriteString(": ")
		printValue(b, a.Value)
	}
	b.WriteString(")")
}

func printValue(b *strings.Builder, v ast.Value) {
	switch n := v.(type) {
	case *ast.IntValue:
		b.WriteString(n.Value)
	case *ast.FloatValue:
		b.WriteString(n.Value)
	case *ast.StringValue:
		b.WriteString(strconv.Quote(n.Value))
	case *ast.BooleanValue:
		if n.Value {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case *ast.EnumValue:
		b.WriteString(n.Value)
	case *ast.Variable:
		b.WriteString("$" + n.Name.Value)
	case *ast.ListValue:
		b.WriteString("[")
		for i, item := range n.Values {
			if i > 0 {
				b.WriteString(", ")
			}
			printValue(b, item)
		}
		b.WriteString("]")
	case *ast.ObjectValue:
		b.WriteString("{")
		for i, f := range n.Fields {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(f.Name.Value + ": ")
			printValue(b, f.Value)
		}
		b.WriteString("}")
	default:
		b.WriteString("null")
	}
}

func printSelection(b *strings.Builder, sel *ast.SelectionSet, frags map[string]ast.Definition) {
	if sel == nil {
		return
	}
	b.WriteString("{ ")
	sep := ""
	for _, s := range sel.Selections {
		switch n := s.(type) {
		case *ast.Field:
			b.WriteString(sep)
			if n.Alias != nil && n.Alias.Value != n.Name.Value {
				b.WriteString(n.Alias.Value + ": ")
			}
			b.WriteString(n.Name.Value)
			printArguments(b, n.Arguments)
			if n.SelectionSet != nil {
				b.WriteString(" ")
				printSelection(b, n.SelectionSet, frags)
			}
			sep = " "
		case *ast.FragmentSpread:
			b.WriteString(sep)
			b.WriteString("..." + n.Name.Value)
			sep = " "
		case *ast.InlineFragment:
			b.WriteString(sep)
			b.WriteString("... ")
			if n.TypeCondition != nil {
				b.WriteString("on " + n.TypeCondition.Name.Value + " ")
			}
			printSelection(b, n.SelectionSet, frags)
			sep = " "
		}
	}
	b.WriteString(" }")
}

// convertSelection flattens one GraphQL selection set into the compiler's own
// shape, resolving fragment spreads against the document's fragments.
func convertSelection(sel *ast.SelectionSet, frags map[string]ast.Definition) (*SelectionSet, error) {
	if sel == nil {
		return nil, fmt.Errorf("graphql: no selection")
	}
	out := &SelectionSet{}
	for _, s := range sel.Selections {
		switch node := s.(type) {
		case *ast.Field:
			f := SelectedField{Name: node.Name.Value, Alias: node.Name.Value}
			if node.Alias != nil {
				f.Alias = node.Alias.Value
			}
			if len(node.Arguments) > 0 {
				f.Args = map[string]any{}
				for _, a := range node.Arguments {
					f.Args[a.Name.Value] = literalValue(a.Value)
				}
			}
			if node.SelectionSet != nil {
				child, err := convertSelection(node.SelectionSet, frags)
				if err != nil {
					return nil, err
				}
				f.Select = child
			}
			out.Fields = append(out.Fields, f)
		case *ast.InlineFragment:
			child, err := convertSelection(node.SelectionSet, frags)
			if err != nil {
				return nil, err
			}
			out.Fields = append(out.Fields, child.Fields...)
		case *ast.FragmentSpread:
			def, ok := frags[node.Name.Value]
			if !ok {
				return nil, fmt.Errorf("graphql: unknown fragment %q", node.Name.Value)
			}
			frag, ok := def.(*ast.FragmentDefinition)
			if !ok {
				return nil, fmt.Errorf("graphql: %q is not a fragment", node.Name.Value)
			}
			child, err := convertSelection(frag.SelectionSet, frags)
			if err != nil {
				return nil, err
			}
			out.Fields = append(out.Fields, child.Fields...)
		default:
			return nil, fmt.Errorf("graphql: unsupported selection %T", s)
		}
	}
	return out, nil
}

// literalValue reads a GraphQL literal into a plain Go value. Variables are
// resolved by the executor before the resolver runs, so only inline literals
// reach here.
func literalValue(v ast.Value) any {
	switch node := v.(type) {
	case *ast.IntValue:
		var n int
		fmt.Sscanf(node.Value, "%d", &n)
		return n
	case *ast.FloatValue:
		var f float64
		fmt.Sscanf(node.Value, "%g", &f)
		return f
	case *ast.StringValue:
		return node.Value
	case *ast.BooleanValue:
		return node.Value
	case *ast.EnumValue:
		return node.Value
	case *ast.ListValue:
		out := make([]any, 0, len(node.Values))
		for _, item := range node.Values {
			out = append(out, literalValue(item))
		}
		return out
	case *ast.ObjectValue:
		out := map[string]any{}
		for _, f := range node.Fields {
			out[f.Name.Value] = literalValue(f.Value)
		}
		return out
	default:
		return nil
	}
}

// resolveSessionVar resolves a bare `x-hasura-*` word from the request's
// claims, so a policy filter is per request.
func resolveSessionVar(v any, claims map[string]any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	if strings.HasPrefix(strings.ToLower(s), "x-hasura-") {
		return claims[strings.ToLower(s)]
	}
	return v
}

// WithClaims returns a context carrying the request's claims, which policy
// filters read.
func WithClaims(ctx context.Context, c map[string]any) context.Context {
	lower := map[string]any{}
	for k, v := range c {
		lower[strings.ToLower(k)] = v
	}
	return context.WithValue(ctx, claimsKey, lower)
}

var _ = graphql.String
