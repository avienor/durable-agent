// Command comments lists the Go comments of a tree and deletes chosen ones.
// It is the tool behind the delete-comment skill.
//
//	go run ./scripts/comments list [dir]         one JSON object per comment
//	go run ./scripts/comments delete <idfile>    delete the listed comments
//
// An id is "path:start-end", path relative to the current directory. list
// leaves out directives and the cgo preamble. delete rewrites nothing unless
// every listed comment is found, none is a directive or the cgo preamble,
// and every edited file keeps the same tokens once comments are skipped.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type comment struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"` // doc-exported, doc-unexported or inline
	Target   string `json:"target,omitempty"`
	Trailing bool   `json:"trailing"` // after code on the same line
	Lines    int    `json:"lines"`
	Text     string `json:"text"`
}

func main() {
	if len(os.Args) < 2 {
		fail("usage: comments list [dir] | comments delete <idfile>")
	}
	switch os.Args[1] {
	case "list":
		dir := "."
		if len(os.Args) > 2 {
			dir = os.Args[2]
		}
		list(dir)
	case "delete":
		if len(os.Args) != 3 {
			fail("usage: comments delete <idfile>")
		}
		del(os.Args[2])
	default:
		fail("unknown command " + os.Args[1])
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}

func list(dir string) {
	enc := json.NewEncoder(os.Stdout)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && p != dir && strings.HasPrefix(d.Name(), ".") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, src, parser.ParseComments)
		if err != nil {
			return err
		}
		lines := strings.Split(string(src), "\n")
		docs := docTargets(f)
		for _, g := range f.Comments {
			if machine(f, g) {
				continue
			}
			s, e := fset.Position(g.Pos()), fset.Position(g.End())
			c := comment{
				ID:       fmt.Sprintf("%s:%d-%d", p, s.Line, e.Line),
				Kind:     "inline",
				Trailing: strings.TrimSpace(lines[s.Line-1][:s.Column-1]) != "",
				Lines:    e.Line - s.Line + 1,
				Text:     g.Text(),
			}
			if t, ok := docs[g]; ok {
				c.Target = t
				c.Kind = "doc-unexported"
				if name := t[strings.LastIndex(t, " ")+1:]; ast.IsExported(name) || strings.HasPrefix(t, "package ") {
					c.Kind = "doc-exported"
				}
			}
			if err := enc.Encode(c); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		fail(err.Error())
	}
}

// machine reports whether g means something to the toolchain: it holds a
// directive, or it is the cgo preamble. Equal tokens without comments do
// not prove that deleting such a group leaves the build unchanged.
func machine(f *ast.File, g *ast.CommentGroup) bool {
	for _, c := range g.List {
		for _, prefix := range []string{"//go:", "//line ", "//export ", "// +build", "//nolint"} {
			if strings.HasPrefix(c.Text, prefix) {
				return true
			}
		}
	}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			continue
		}
		for _, s := range gd.Specs {
			is := s.(*ast.ImportSpec)
			if is.Path.Value == `"C"` && (gd.Doc == g || is.Doc == g) {
				return true
			}
		}
	}
	return false
}

// docTargets maps each doc comment to "kind name" of what it documents.
func docTargets(f *ast.File) map[*ast.CommentGroup]string {
	docs := map[*ast.CommentGroup]string{}
	if f.Doc != nil {
		docs[f.Doc] = "package " + f.Name.Name
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Doc != nil {
				docs[x.Doc] = "func " + x.Name.Name
			}
		case *ast.GenDecl:
			if x.Doc != nil && len(x.Specs) == 1 {
				switch s := x.Specs[0].(type) {
				case *ast.TypeSpec:
					docs[x.Doc] = "type " + s.Name.Name
				case *ast.ValueSpec:
					docs[x.Doc] = x.Tok.String() + " " + s.Names[0].Name
				}
			}
		case *ast.TypeSpec:
			if x.Doc != nil {
				docs[x.Doc] = "type " + x.Name.Name
			}
		case *ast.ValueSpec:
			if x.Doc != nil {
				docs[x.Doc] = "value " + x.Names[0].Name
			}
		case *ast.Field:
			if x.Doc != nil && len(x.Names) > 0 {
				docs[x.Doc] = "field " + x.Names[0].Name
			}
		}
		return true
	})
	return docs
}

func del(idfile string) {
	want, err := readIDs(idfile)
	if err != nil {
		fail(err.Error())
	}
	paths := make([]string, 0, len(want))
	for p := range want {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := map[string][]byte{}
	comments, lines := 0, 0
	for _, p := range paths {
		res, n, err := deleteIn(p, want[p])
		if err != nil {
			fail(err.Error())
		}
		out[p] = res
		comments += len(want[p])
		lines += n
	}
	for _, p := range paths {
		if err := os.WriteFile(p, out[p], 0o644); err != nil {
			fail(err.Error())
		}
	}
	fmt.Printf("deleted %d comments in %d files, %d lines gone; tokens unchanged\n", comments, len(paths), lines)
}

// readIDs returns, per file, the start lines of the listed comments. Only
// the first field of each line counts, so a TSV of verdicts works as is.
func readIDs(idfile string) (map[string]map[int]bool, error) {
	fh, err := os.Open(idfile)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	want := map[string]map[int]bool{}
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 {
			continue
		}
		id := fields[0]
		i := strings.LastIndex(id, ":")
		if i < 0 {
			return nil, fmt.Errorf("bad id %q", id)
		}
		start, err := strconv.Atoi(strings.SplitN(id[i+1:], "-", 2)[0])
		if err != nil {
			return nil, fmt.Errorf("bad id %q", id)
		}
		if want[id[:i]] == nil {
			want[id[:i]] = map[int]bool{}
		}
		want[id[:i]][start] = true
	}
	return want, sc.Err()
}

// deleteIn returns p's source without the comment groups that start on the
// given lines, gofmt'ed, and how many whole lines went.
func deleteIn(p string, starts map[int]bool) ([]byte, int, error) {
	src, err := os.ReadFile(p)
	if err != nil {
		return nil, 0, err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, p, src, parser.ParseComments)
	if err != nil {
		return nil, 0, err
	}
	lines := strings.Split(string(src), "\n")
	drop := map[int]bool{}
	cut := map[int]int{} // line -> column of a trailing comment
	found := 0
	for _, g := range f.Comments {
		s, e := fset.Position(g.Pos()), fset.Position(g.End())
		if !starts[s.Line] {
			continue
		}
		found++
		if machine(f, g) {
			return nil, 0, fmt.Errorf("%s:%d: a directive or the cgo preamble", p, s.Line)
		}
		if strings.TrimSpace(lines[e.Line-1][e.Column-1:]) != "" {
			return nil, 0, fmt.Errorf("%s:%d: code after the comment", p, e.Line)
		}
		if strings.TrimSpace(lines[s.Line-1][:s.Column-1]) != "" {
			cut[s.Line] = s.Column
			continue
		}
		for l := s.Line; l <= e.Line; l++ {
			drop[l] = true
		}
	}
	if found != len(starts) {
		return nil, 0, fmt.Errorf("%s: found %d of %d listed comments", p, found, len(starts))
	}
	kept := make([]string, 0, len(lines))
	for i, l := range lines {
		if drop[i+1] {
			continue
		}
		if c, ok := cut[i+1]; ok {
			l = strings.TrimRight(l[:c-1], " \t")
		}
		kept = append(kept, l)
	}
	res, err := format.Source([]byte(strings.Join(kept, "\n")))
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %v", p, err)
	}
	before, err := tokens(src)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %v", p, err)
	}
	after, err := tokens(res)
	if err != nil || after != before {
		return nil, 0, fmt.Errorf("%s: tokens changed", p)
	}
	return res, len(drop), nil
}

// tokens returns src's token stream with comments skipped.
func tokens(src []byte) (string, error) {
	var s scanner.Scanner
	errs := 0
	s.Init(token.NewFileSet().AddFile("", -1, len(src)), src, func(token.Position, string) { errs++ }, 0)
	var b strings.Builder
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		fmt.Fprintf(&b, "%d %q\n", tok, lit)
	}
	if errs > 0 {
		return "", fmt.Errorf("%d scan errors", errs)
	}
	return b.String(), nil
}
