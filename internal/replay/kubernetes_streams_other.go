//go:build !unix

package replay

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// streams are unavailable where named pipes are: the Kubernetes engine runs in a Linux Pod.
type streams struct{}

func openStreams(string, bool) (*streams, error) {
	return nil, errors.New("the kubernetes engine runs on Linux only")
}

func (s *streams) copy(io.Reader, io.Writer, io.Writer) <-chan error { return nil }
func (s *streams) end()                                              {}
func (s *streams) close()                                            {}

// EngineExec is the command `engine-exec` of the Kubernetes engine, which runs in Linux containers only.
func EngineExec([]string) int {
	fmt.Fprintln(os.Stderr, "engine-exec runs in a Linux container only")
	return 126
}
