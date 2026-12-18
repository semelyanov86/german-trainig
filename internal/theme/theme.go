package theme

import (
	"fmt"
	"math/rand"
	"os"
	"strings"
	"time"
)

func RandomTheme(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read themes file %s: %w", path, err)
	}
	var themes []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			themes = append(themes, line)
		}
	}
	if len(themes) == 0 {
		return "", fmt.Errorf("no themes found in %s", path)
	}

	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	return themes[rng.Intn(len(themes))], nil
}
