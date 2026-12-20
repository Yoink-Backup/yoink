package coordinator

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/contentdigest"
)

// candidateImage reads one mounted value per pass. The file selects a digest only.
// Never include the contents of a misconfigured mount in an error.
func candidateImage(base, path string) (string, error) {
	repo, _, ok := strings.Cut(base, "@")
	if !ok || repo == "" {
		return "", errors.New("candidate requires an image repository")
	}
	if tag := strings.LastIndex(repo, ":"); tag > strings.LastIndex(repo, "/") {
		repo = repo[:tag]
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open candidate digest: %w", err)
	}
	defer f.Close()
	const size = len("sha256:") + 64
	raw, err := io.ReadAll(io.LimitReader(f, int64(size)+2))
	if err != nil {
		return "", fmt.Errorf("read candidate digest: %w", err)
	}
	digest := strings.TrimSuffix(string(raw), "\n")
	if _, err := contentdigest.PlatformImageDigest(digest); len(digest) != size || err != nil {
		return "", errors.New("candidate file must contain one lowercase sha256 digest")
	}
	return repo + "@" + digest, nil
}
