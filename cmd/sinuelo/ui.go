package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/ErnandesCavalheiro/sinuelo/internal/logx"
)

// ui writes human output. Colors only on a terminal, never with NO_COLOR.
type ui struct {
	out, err io.Writer
	color    bool
}

func newUI() *ui {
	_, noColor := os.LookupEnv("NO_COLOR")
	color := !noColor && logx.IsTerminal(os.Stdout) && logx.EnableVT(os.Stdout)
	return &ui{out: os.Stdout, err: os.Stderr, color: color}
}

const (
	cReset  = "\x1b[0m"
	cDim    = "\x1b[2m"
	cBold   = "\x1b[1m"
	cRed    = "\x1b[31m"
	cGreen  = "\x1b[32m"
	cYellow = "\x1b[33m"
	cCyan   = "\x1b[36m"
	cMag    = "\x1b[35m"
)

func (u *ui) c(code, s string) string {
	if !u.color || s == "" {
		return s
	}
	return code + s + cReset
}

func (u *ui) dim(s string) string   { return u.c(cDim, s) }
func (u *ui) bold(s string) string  { return u.c(cBold, s) }
func (u *ui) red(s string) string   { return u.c(cRed, s) }
func (u *ui) green(s string) string { return u.c(cGreen, s) }
func (u *ui) yel(s string) string   { return u.c(cYellow, s) }
func (u *ui) cyan(s string) string  { return u.c(cCyan, s) }

func (u *ui) printf(f string, a ...any) { fmt.Fprintf(u.out, f, a...) }

// check prints a doctor-style line: "  ✓ label   detail".
func (u *ui) check(state, label, detail string) {
	sym := map[string]string{"ok": u.green("✓"), "warn": u.yel("!"), "fail": u.red("✗"), "info": u.dim("·")}[state]
	u.printf("  %s %s %s\n", sym, padRight(label, 14), detail)
}

// hint prints an indented suggestion: "    → docker compose up -d".
func (u *ui) hint(s string) { u.printf("    %s %s\n", u.dim("→"), s) }

// status colors a run status.
func (u *ui) status(s string) string {
	switch s {
	case "COMPLETED":
		return u.green(s)
	case "FAILED":
		return u.red(s)
	case "RUNNING":
		return u.cyan(s)
	case "SUSPENDED", "WAITING":
		return u.c(cMag, s)
	case "CANCELLED", "PENDING":
		return u.dim(s)
	case "UNKNOWN":
		return u.red(s)
	}
	return s
}

// table renders aligned columns; ANSI codes do not count toward width.
type table struct {
	u    *ui
	rows [][]string
}

func (u *ui) table(header ...string) *table {
	t := &table{u: u}
	h := make([]string, len(header))
	for i, s := range header {
		h[i] = u.dim(strings.ToUpper(s))
	}
	t.rows = append(t.rows, h)
	return t
}

func (t *table) row(cells ...any) {
	r := make([]string, len(cells))
	for i, c := range cells {
		r[i] = fmt.Sprint(c)
	}
	t.rows = append(t.rows, r)
}

func (t *table) flush() {
	widths := map[int]int{}
	for _, r := range t.rows {
		for i, c := range r {
			widths[i] = max(widths[i], visible(c))
		}
	}
	w := tabwriter.NewWriter(t.u.out, 0, 0, 0, ' ', 0)
	for _, r := range t.rows {
		var b strings.Builder
		for i, c := range r {
			b.WriteString(c)
			if i < len(r)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-visible(c)+2))
			}
		}
		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
	w.Flush()
}

func visible(s string) int {
	n, esc := 0, false
	for _, r := range s {
		switch {
		case r == '\x1b':
			esc = true
		case esc:
			if r == 'm' {
				esc = false
			}
		default:
			n++
		}
	}
	return n
}

func padRight(s string, n int) string {
	if k := utf8.RuneCountInString(s); k < n {
		return s + strings.Repeat(" ", n-k)
	}
	return s
}

// ago prints "12s ago", "3m ago", "2h ago", "4d ago".
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func money(usd float64) string {
	switch {
	case usd == 0:
		return "$0"
	case usd < 0.01:
		return fmt.Sprintf("$%.4f", usd)
	}
	return fmt.Sprintf("$%.2f", usd)
}

func truncate(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// plural prints "1 step", "3 steps".
func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}
