package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// goPackageDirs는 CODEOWNERS 줄이 있어야 하는 디렉터리다. Go 파일이 있는 최상위 디렉터리와
// cmd 아래 프로그램이며, cmd는 프로그램마다 맡는 경계가 달라 한 줄로 묶지 않는다.
func goPackageDirs(root string) ([]string, error) {
	var dirs []string
	add := func(parent string) error {
		entries, err := os.ReadDir(filepath.Join(root, parent))
		if err != nil {
			return err
		}
		for _, e := range entries {
			dir := filepath.Join(parent, e.Name())
			if !e.IsDir() || dir == "cmd" || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			found := false
			err := filepath.WalkDir(filepath.Join(root, dir), func(_ string, f fs.DirEntry, err error) error {
				if err == nil && !f.IsDir() && filepath.Ext(f.Name()) == ".go" {
					found = true
					return fs.SkipAll
				}
				return err
			})
			if err != nil {
				return err
			}
			if found {
				dirs = append(dirs, "/"+filepath.ToSlash(dir)+"/")
			}
		}
		return nil
	}
	if err := add("."); err != nil {
		return nil, err
	}
	return dirs, add("cmd")
}

// packageOwnerProblems는 Go 패키지 디렉터리마다 자기 줄이 있고, 그 줄의 소유자가 런타임 담당 팀이며,
// 뒤의 상위 경로 줄이 덮어쓰지 않는지 본다.
func packageOwnerProblems(root string) ([]string, error) {
	t, err := readTeams(root)
	if err != nil {
		return nil, err
	}
	rules, problems, err := readCodeowners(root)
	if err != nil {
		return nil, err
	}
	dirs, err := goPackageDirs(root)
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		var last rule
		for _, r := range rules {
			if strings.HasPrefix(dir, r.path) {
				last = r
			}
		}
		if last.path != dir {
			problems = append(problems, fmt.Sprintf("%s 줄이 없거나 뒤의 %q 줄이 덮어씀", dir, last.path))
			continue
		}
		if len(last.owners) == 0 {
			problems = append(problems, dir+" 줄에 소유자가 없음")
		}
		for _, o := range last.owners {
			if login, ok := strings.CutPrefix(o, "@"); !ok || !t.has(t.Runtime, login) {
				problems = append(problems, fmt.Sprintf("%s 소유자 %s가 %s 구성원이 아님", dir, o, t.Runtime))
			}
		}
	}
	return problems, nil
}

func TestPackagesHaveCodeowners(t *testing.T) {
	problems, err := packageOwnerProblems(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) > 0 {
		t.Errorf("%s:\n%s", codeownersFile, strings.Join(problems, "\n"))
	}
}

func TestPackageOwnerProblems(t *testing.T) {
	base := func() tree {
		return tree{
			teamsFile:                 "runtime: run\nmembers:\n  run: [run-a]\n  doc: [doc-a]\n",
			codeownersFile:            "/gateway/ @run-a\n/worker/ @run-a\n/cmd/gateway/ @run-a\n",
			"gateway/slack/app.go":    "package slack\n",
			"worker/worker.go":        "package worker\n",
			"cmd/gateway/main.go":     "package main\n",
			"docs/guide.md":           "글\n",
			".cache/generated/gen.go": "package gen\n",
		}
	}
	cases := []struct {
		name string
		edit func(h tree)
		want []string
	}{
		{"모두 있음", func(tree) {}, nil},
		{"새 최상위 패키지", func(h tree) { h["netout/netout.go"] = "package netout\n" }, []string{`/netout/ 줄이 없거나 뒤의 "" 줄이 덮어씀`}},
		{"Go 파일이 하위 폴더에만 있는 새 패키지", func(h tree) { h["internal/db/db.go"] = "package db\n" }, []string{`/internal/ 줄이 없거나 뒤의 "" 줄이 덮어씀`}},
		{"cmd의 새 프로그램", func(h tree) { h["cmd/publisher/main.go"] = "package main\n" }, []string{`/cmd/publisher/ 줄이 없거나 뒤의 "" 줄이 덮어씀`}},
		{"cmd 전체 줄만 있음", func(h tree) { h[codeownersFile] = "/gateway/ @run-a\n/worker/ @run-a\n/cmd/ @run-a\n" }, []string{`/cmd/gateway/ 줄이 없거나 뒤의 "/cmd/" 줄이 덮어씀`}},
		{"뒤의 상위 경로 줄이 덮어씀", func(h tree) { h[codeownersFile] += "/cmd/ @run-a\n" }, []string{`/cmd/gateway/ 줄이 없거나 뒤의 "/cmd/" 줄이 덮어씀`}},
		{"소유자 없는 줄", func(h tree) { h[codeownersFile] += "/worker/\n" }, []string{"/worker/ 줄에 소유자가 없음"}},
		{"런타임 담당이 아닌 소유자", func(h tree) { h[codeownersFile] += "/worker/ @run-a @doc-a\n" }, []string{"/worker/ 소유자 @doc-a가 run 구성원이 아님"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := base()
			c.edit(h)
			got, err := packageOwnerProblems(h.write(t))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("문제 = %q, 기대 %q", got, c.want)
			}
		})
	}
}
