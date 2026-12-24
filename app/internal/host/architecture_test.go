package core_test

import (
	"os/exec"
	"strings"
	"testing"
)

// Check production dependencies transitively. Test fixtures may use real adapters.
func TestExecutionDependencies(t *testing.T) {
	const kernel = "github.com/afterlune/lune"
	const app = kernel + "/app/"
	for _, pkg := range []string{kernel, app + "internal/host/internal/agentloop"} {
		t.Run(pkg, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", pkg)
			data, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			for _, dep := range strings.Fields(string(data)) {
				if pkg == kernel && dep != kernel {
					t.Errorf("kernel requires nonstandard dependency %s", dep)
				}
				if strings.HasPrefix(dep, app+"adapters/") || strings.HasPrefix(dep, app+"extensions/") || dep == app+"internal/host/storage/memory" || dep == app+"internal/host" {
					t.Errorf("execution depends on concrete host or adapter %s", dep)
				}
			}
		})
	}
}
