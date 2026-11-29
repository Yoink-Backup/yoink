package offline

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/Yoink-Backup/yoink/internal/assetapproval"
	"github.com/Yoink-Backup/yoink/internal/flagset"
)

func (e *Env) verifyAsset(ctx context.Context, args []string) error {
	fs := flagset.New("verify-asset", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	asset := fs.String("asset", "", "local retained asset file")
	approval := fs.String("approval", "", "DSSE asset approval")
	role := fs.String("role", "", "expected asset role")
	platform := fs.String("platform", "", "expected OS and architecture")
	var keys []string
	fs.Func("trusted-key", "independently provisioned Ed25519 public key (repeatable)", func(s string) error { keys = append(keys, s); return nil })
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *asset == "" || *approval == "" || *role == "" || *platform == "" || len(keys) == 0 {
		return usageError{errors.New("verify-asset needs --asset, --approval, --role, --platform and --trusted-key")}
	}
	digest, err := assetapproval.Verify(ctx, *asset, *approval, *role, *platform, keys)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.Out, "verified %s for %s at %s\n", *role, *platform, digest)
	return nil
}
