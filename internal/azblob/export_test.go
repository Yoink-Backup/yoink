package azblob

import (
	"context"
	"net/http"
	"net/url"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Create makes the container, for the tests against the emulator.
func (c *Container) Create(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodPut, c.containerURL(url.Values{"restype": {"container"}}), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errorOf("create container", resp)
	}
	return nil
}

var _ = store.Error{}
