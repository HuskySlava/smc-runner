// Package prompts holds the built-in step prompts. A project can override any
// of them with a file of the same name in <project>/.smc/prompts/.
package prompts

import (
	"embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed *.md
var builtin embed.FS

// Load returns the override from dir if it exists, else the built-in prompt.
func Load(dir, name string) (string, error) {
	if dir != "" {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err == nil {
			return string(b), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	b, err := builtin.ReadFile(name)
	return string(b), err
}
