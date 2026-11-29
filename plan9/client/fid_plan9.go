package client

import (
	"context"
	"os"
)

type Fid struct {
	*os.File
}

// ReadContext is like Read, but returns ctx.Err() without reading if
// ctx is already done. A read in progress is not interrupted.
func (fid *Fid) ReadContext(ctx context.Context, b []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return fid.Read(b)
}
