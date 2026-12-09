package naming

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// The restore jobs get the marker path via env, but util.sh keeps a fallback
// for older operators. Bootstrap reads RestoredMarkerFile, so they must match.
func TestRestoredMarkerFileMatchesUtilSh(t *testing.T) {
	t.Parallel()

	b, err := os.ReadFile(filepath.Join("..", "..", "build", "lib", "util.sh"))
	if err != nil {
		t.Fatalf("read util.sh: %v", err)
	}

	re := regexp.MustCompile(EnvRestoredMarkerFile + `=\$\{` + EnvRestoredMarkerFile + `:-([^}]+)\}`)
	m := re.FindSubmatch(b)
	if m == nil {
		t.Fatalf("util.sh does not define %s with a fallback", EnvRestoredMarkerFile)
	}
	if got := string(m[1]); got != RestoredMarkerFile {
		t.Fatalf("util.sh fallback %q != naming.RestoredMarkerFile %q", got, RestoredMarkerFile)
	}
}
