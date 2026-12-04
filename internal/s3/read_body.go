package s3

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

func (c *Client) listBody(ctx context.Context, bucket string, q url.Values, limit int64, action, op string) ([]byte, error) {
	return c.readBody(ctx, bucket, c.base(bucket)+"/?"+q.Encode(), limit, action, op)
}

// Discard partial responses before retrying the same listing page or object version.
func (c *Client) readBody(ctx context.Context, bucket, address string, limit int64, action, op string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		body, err := c.readBodyOnce(ctx, bucket, address, limit, action, op)
		if err == nil {
			return body, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var network net.Error
		transient := errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || (errors.As(err, &network) && network.Timeout())
		if !transient || attempt >= 2 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After((100 * time.Millisecond) << attempt):
		}
	}
}

func (c *Client) readBodyOnce(ctx context.Context, bucket, address string, limit int64, action, op string) ([]byte, error) {
	resp, err := c.do(ctx, http.MethodGet, address, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, errorOf(action, bucket, op, resp)
	}
	return store.ReadLimited(resp.Body, limit)
}
