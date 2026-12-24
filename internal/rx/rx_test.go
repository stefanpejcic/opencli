// ##############################################################################
// Script Name: internal/rx/rx_test.go
// Description: Tests for the regular expressions compiled on first use.
// Usage: go test ./internal/rx/
// Author: Stefan Pejcic
// Created: 24.12.2026
// Last Modified: 24.12.2026
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package rx

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestSameAsRegexp(t *testing.T) {
	r, want := New(`([a-z]+)=([0-9]*)`), regexp.MustCompile(`([a-z]+)=([0-9]*)`)
	in := "a=1 bc=22 d="
	if got := r.ReplaceAllString(in, "$2:$1"); got != want.ReplaceAllString(in, "$2:$1") {
		t.Fatalf("got %q", got)
	}
	if got := r.FindAllStringSubmatch(in, -1); len(got) != 3 || got[1][2] != "22" {
		t.Fatalf("got %q", got)
	}
}

func TestNewLongest(t *testing.T) {
	if got := New(`a|ab`).FindString("ab"); got != "a" {
		t.Fatalf("got %q", got)
	}
	if got := NewLongest(`a|ab`).FindString("ab"); got != "ab" {
		t.Fatalf("got %q", got)
	}
}

func TestParallelFirstUse(t *testing.T) {
	r := New(`^x+$`)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if !r.MatchString("xxx") {
				t.Error("no match")
			}
		})
	}
	wg.Wait()
}

// patterns compile lazily, so a typo has to fail here and not on a server
func TestAllPatternsCompile(t *testing.T) {
	n := 0
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(node ast.Node) bool {
			c, ok := node.(*ast.CallExpr)
			if !ok || len(c.Args) != 1 {
				return true
			}
			s, ok := c.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := s.X.(*ast.Ident); !ok || x.Name != "rx" || s.Sel.Name != "New" && s.Sel.Name != "NewLongest" {
				return true
			}
			pos := fset.Position(c.Pos())
			expr, ok := literal(c.Args[0])
			if !ok {
				t.Errorf("%s: pattern has to be made of string literals and constants", pos)
				return true
			}
			n++
			if _, err := regexp.Compile(expr); err != nil {
				t.Errorf("%s: %v", pos, err)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n < 400 {
		t.Fatalf("found only %d patterns", n)
	}
}

func literal(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.Ident:
		return "x", true // a constant path joined into the pattern
	case *ast.BasicLit:
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.BinaryExpr:
		a, ok1 := literal(e.X)
		b, ok2 := literal(e.Y)
		return a + b, ok1 && ok2
	}
	return "", false
}
