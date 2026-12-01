package replay

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// WriteBinding writes a binding's keys as the files of dir that a step reads at /bindings/<name>: each one replaced
// whole (a new file renamed over the old), so that a step reading a key while its keys are renewed reads the old value
// or the new one, never part of either.
func WriteBinding(dir, binding string, keys map[string]string) error {
	for k, v := range keys {
		if strings.ContainsAny(k, "/\x00") || k == "." || k == ".." {
			return fmt.Errorf("the binding %s's key %q names no file", binding, k)
		}
		f, err := os.CreateTemp(dir, ".renewed-*")
		if err != nil {
			return err
		}
		_, err = f.WriteString(v)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Chmod(f.Name(), 0o400)
		}
		if err == nil {
			err = os.Rename(f.Name(), filepath.Join(dir, k))
		}
		if err != nil {
			_ = os.Remove(f.Name())
			return err
		}
	}
	return nil
}

// keepBinding runs refresh for a step's binding files in dir until the returned stop, which waits for it to end.
func keepBinding(ctx context.Context, refresh func(context.Context, func(map[string]string) error), dir, binding string) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		refresh(ctx, func(keys map[string]string) error { return WriteBinding(dir, binding, keys) })
	}()
	return func() {
		cancel()
		<-done
	}
}
