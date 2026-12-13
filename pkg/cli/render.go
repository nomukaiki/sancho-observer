package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

func (c *call) printJSON(v any) error {
	enc := json.NewEncoder(c.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// printTable prints rows with the given columns first, then any other scalar columns.
func (c *call) printTable(rows []map[string]any, first []string) {
	writeTable(c.Stdout, rows, first)
}

func writeTable(w io.Writer, rows []map[string]any, first []string) {
	if len(rows) == 0 {
		fmt.Fprintln(w, "(none)")
		return
	}
	cols := columns(rows, first)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	head := make([]string, len(cols))
	for i, col := range cols {
		head[i] = strings.ToUpper(strings.ReplaceAll(col, "_", " "))
	}
	fmt.Fprintln(tw, strings.Join(head, "\t"))
	for _, r := range rows {
		cells := make([]string, len(cols))
		for i, col := range cols {
			cells[i] = cell(r[col])
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()
}

// columns picks the table columns: first (when present), then other scalar fields in a
// stable order, up to eight.
func columns(rows []map[string]any, first []string) []string {
	present := map[string]bool{}
	for _, r := range rows {
		for k, v := range r {
			if isScalar(v) {
				present[k] = true
			}
		}
	}
	var cols []string
	for _, f := range first {
		if present[f] {
			cols = append(cols, f)
			delete(present, f)
		}
	}
	if len(first) > 0 && len(cols) > 0 && first[len(first)-1] == "" {
		return cols // only the listed columns
	}
	var rest []string
	for k := range present {
		rest = append(rest, k)
	}
	sort.Slice(rest, func(i, j int) bool {
		return rank(rest[i]) < rank(rest[j]) || rank(rest[i]) == rank(rest[j]) && rest[i] < rest[j]
	})
	cols = append(cols, rest...)
	if len(cols) > 8 {
		cols = cols[:8]
	}
	return cols
}

// rank orders the usual identifying columns first.
func rank(k string) int {
	for i, p := range []string{"name", "tool", "value", "id", "title", "status", "calls", "errors", "error_rate"} {
		if k == p {
			return i
		}
	}
	return 100
}

func isScalar(v any) bool {
	switch v.(type) {
	case nil, string, float64, bool:
		return true
	}
	return false
}

func cell(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		if t, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return t.Local().Format("2006-01-02 15:04")
		}
		if len(x) > 60 {
			return x[:57] + "..."
		}
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', 3, 64)
	case bool:
		if x {
			return "yes"
		}
		return "no"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// renderResult prints a tool result for people: the tool's summary when it has one,
// otherwise its scalar fields and each list as a table.
func (c *call) renderResult(text string, v any, first []string) {
	if strings.TrimSpace(text) != "" {
		fmt.Fprintln(c.Stdout, strings.TrimSpace(text))
		return
	}
	m, ok := v.(map[string]any)
	if !ok {
		if list, ok := v.([]any); ok {
			writeTable(c.Stdout, objects(list), first)
			return
		}
		fmt.Fprintln(c.Stdout, cell(v))
		return
	}
	var keys, lists []string
	for k, x := range m {
		if isScalar(x) {
			keys = append(keys, k)
		} else if l, ok := x.([]any); ok && len(objects(l)) == len(l) {
			lists = append(lists, k)
		} else {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	sort.Strings(lists)
	for _, k := range keys {
		writeField(c.Stdout, "", k, m[k])
	}
	for i, k := range lists {
		if len(keys) > 0 || i > 0 || len(lists) > 1 {
			fmt.Fprintf(c.Stdout, "\n%s:\n", strings.ToUpper(strings.ReplaceAll(k, "_", " ")))
		}
		writeTable(c.Stdout, objects(m[k].([]any)), first)
	}
}

func objects(l []any) []map[string]any {
	var out []map[string]any
	for _, x := range l {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// writeField prints "key: value"; an object becomes "key:" with its fields indented below
// (two levels deep, then JSON), so headline numbers read as a list rather than a JSON blob.
func writeField(w io.Writer, indent, k string, v any) {
	name := strings.ReplaceAll(k, "_", " ")
	if o, ok := v.(map[string]any); ok && len(o) > 0 && len(indent) < 4 {
		fmt.Fprintf(w, "%s%s:\n", indent, name)
		sub := make([]string, 0, len(o))
		for sk := range o {
			sub = append(sub, sk)
		}
		sort.Strings(sub)
		for _, sk := range sub {
			writeField(w, indent+"  ", sk, o[sk])
		}
		return
	}
	fmt.Fprintf(w, "%s%s: %s\n", indent, name, cell(v))
}
