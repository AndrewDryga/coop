package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestDocsReadersAreSelected(t *testing.T) {
	data, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	run, err := targetSelection(string(data), "docs-tests", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(makeRecipes(string(data))["docs-tests"], " "), "-count=1") {
		t.Fatal("docs-tests must bypass the Go result cache because it reads repository pages")
	}
	readers, err := docsReaders(".")
	if err != nil {
		t.Fatal(err)
	}
	for pkg, names := range readers {
		for _, name := range names {
			if !slices.Contains(run.pkgs, pkg) || !run.pattern.MatchString(name) {
				t.Errorf("%s: %s reads docs but docs-tests does not select it", pkg, name)
			}
		}
	}
}

// Find page paths in function bodies, including slices and filepath.Join, and follow local
// helpers across test files. Parse declarations so comments and embedded source do not count.
// gendocs already runs its complete package in docs-check.
func docsReaders(root string) (map[string][]string, error) {
	type function struct {
		name, pkg string
		page      bool
		readsFile bool
		calls     []string
	}
	var functions []function
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != root && (strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") || entry.Name() == "testdata" || path == filepath.Join(root, "tools", "gendocs")) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		pkg, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil {
				continue
			}
			f := function{name: fn.Name.Name, pkg: filepath.ToSlash(pkg)}
			var page, read bool
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.BasicLit:
					if n.Kind == token.STRING {
						value, _ := strconv.Unquote(n.Value)
						page = page || value == "*.md" || (strings.Contains(value, "docs/") && strings.HasSuffix(value, ".md"))
					}
				case *ast.CallExpr:
					switch callee := n.Fun.(type) {
					case *ast.SelectorExpr:
						read = read || callee.Sel.Name == "ReadFile" || callee.Sel.Name == "Open"
						if callee.Sel.Name == "Join" {
							var parts []string
							for _, arg := range n.Args {
								literal, ok := arg.(*ast.BasicLit)
								if !ok || literal.Kind != token.STRING {
									parts = nil
									break
								}
								value, _ := strconv.Unquote(literal.Value)
								parts = append(parts, value)
							}
							path := strings.Join(parts, "/")
							page = page || (strings.Contains(path, "docs/") && strings.HasSuffix(path, ".md"))
						}
					case *ast.Ident:
						f.calls = append(f.calls, callee.Name)
					}
				}
				return true
			})
			f.page, f.readsFile = page, read
			functions = append(functions, f)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	fileReaders := map[string]bool{}
	for _, f := range functions {
		if f.readsFile {
			fileReaders[f.pkg+"/"+f.name] = true
		}
	}
	propagate := func(readers map[string]bool) {
		for changed := true; changed; {
			changed = false
			for _, f := range functions {
				key := f.pkg + "/" + f.name
				for _, call := range f.calls {
					if !readers[key] && readers[f.pkg+"/"+call] {
						readers[key], changed = true, true
					}
				}
			}
		}
	}
	propagate(fileReaders)
	reading := map[string]bool{}
	for _, f := range functions {
		reading[f.pkg+"/"+f.name] = f.page && fileReaders[f.pkg+"/"+f.name]
	}
	propagate(reading)
	result := map[string][]string{}
	for _, f := range functions {
		if strings.HasPrefix(f.name, "Test") && f.name != "TestMain" && reading[f.pkg+"/"+f.name] {
			result[f.pkg] = append(result[f.pkg], f.name)
		}
	}
	return result, nil
}

func TestDocsReaderDiscovery(t *testing.T) {
	root := t.TempDir()
	write := fixtureWriter(t, root)
	write("internal/new/new_test.go", `package new
func TestUnlisted(t *testing.T) { data, _ := os.ReadFile("../../docs/new.md"); _ = data }
func TestSplitPath(t *testing.T) { _, _ = os.ReadFile(filepath.Join("..", "..", "docs", "box.md")) }
func TestSlice(t *testing.T) { for _, p := range []string{"docs/box.md"} { _, _ = os.ReadFile(p) } }
func TestHelper(t *testing.T) { readPage(t) }
func readPage(t *testing.T) { _, _ = os.ReadFile("../../docs/box.md") }
func TestHelperPath(t *testing.T) { readPath(t, "../../docs/box.md") }
func readPath(t *testing.T, path string) { _, _ = os.ReadFile(path) }
func TestFixture(t *testing.T) { _ = os.WriteFile("docs/box.md", nil, 0600) }
func TestTaskFixture(t *testing.T) { path := filepath.Join(t.TempDir(), "docs", "task.md"); _, _ = os.ReadFile(path) }
func TestComment(t *testing.T) { /* os.ReadFile("docs/box.md") */ }
`)
	write("internal/new/helper_test.go", `package new
func TestCrossFile(t *testing.T) { readPage(t) }
`)
	write("artifacts_test.go", `package main
func TestMarkdown(t *testing.T) { paths, _ := exec.Command("git", "ls-files", "*.md").Output(); _, _ = os.ReadFile(string(paths)) }
`)
	write("tools/gendocs/page_test.go", `package main
func TestAlreadyCovered(t *testing.T) { _, _ = os.ReadFile("../../docs/box.md") }
`)
	found, err := docsReaders(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"TestUnlisted", "TestSplitPath", "TestSlice", "TestHelper", "TestHelperPath", "TestCrossFile"}
	slices.Sort(want)
	slices.Sort(found["internal/new"])
	if len(found) != 2 || !slices.Equal(found["internal/new"], want) || !slices.Equal(found["."], []string{"TestMarkdown"}) {
		t.Fatalf("readers = %v, want %v and the root Markdown scan", found, want)
	}
}
