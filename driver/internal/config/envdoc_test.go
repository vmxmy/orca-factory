package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const envReferenceHeading = "## 配置参考（环境变量）"

var envKeyLiteral = regexp.MustCompile(`^(AGENT|DRIVER|ORCA)_[A-Z0-9_]+$`)

var envKeysNotConfig = map[string]string{
	"AGENT_TIER_":                        "prefix of AGENT_TIER_<档名>; the reference documents it as one AGENT_TIER_<档名> row",
	"ORCA_MODEL_PLACEHOLDER":             "agentcli command template marker, not an environment variable",
	"ORCA_EFFORT_PLACEHOLDER":            "agentcli command template marker, not an environment variable",
	"DRIVER_TEST_STATUS_ISOLATION_CHILD": "testsupport child-process marker, only set by tests",
	"ORCA_PANE_KEY":                      "Orca hook variable injected by Orca; driver only strips it from child environments",
	"ORCA_AGENT_HOOK_PORT":               "Orca hook variable injected by Orca; driver only strips it from child environments",
	"ORCA_AGENT_HOOK_TOKEN":              "Orca hook variable injected by Orca; driver only strips it from child environments",
	"ORCA_TERMINAL_HANDLE":               "terminal handle Orca injects into the executor and resolver terminals; operators never set it",
}

func TestEnvKeysDocumented(t *testing.T) {
	root := filepath.Join("..", "..")
	read := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if value, err := strconv.Unquote(lit.Value); err == nil && envKeyLiteral.MatchString(value) {
				read[value] = true
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !read["AGENT_GH_REPO"] {
		t.Fatalf("collected %d keys without AGENT_GH_REPO; the source walk is broken", len(read))
	}
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(readme), "\n"+envReferenceHeading+"\n")
	if !found {
		t.Fatalf("driver/README.md has no %q section", envReferenceHeading)
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for key := range envKeysNotConfig {
		if !read[key] {
			t.Errorf("exclusion %s is no longer read by driver source; delete it", key)
		}
	}
	var missing []string
	for key := range read {
		if _, excluded := envKeysNotConfig[key]; !excluded && !strings.Contains(section, "`"+key+"`") {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("keys read by driver but missing from %s: %s", envReferenceHeading, strings.Join(missing, " "))
	}
}
