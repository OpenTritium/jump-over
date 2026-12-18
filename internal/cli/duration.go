package cli

import (
	"fmt"
	"time"

	"github.com/alecthomas/kong"
)

// duration wraps time.Duration so Kong accepts "500ms", "5s", "2m".
type duration time.Duration

func (d *duration) Decode(ctx *kong.DecodeContext) error {
	var s string
	if err := ctx.Scan.PopValueInto("duration", &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("expected a duration like 500ms, 5s or 2m")
	}
	*d = duration(v)
	return nil
}

func (d duration) Duration() time.Duration { return time.Duration(d) }
func (d duration) String() string          { return time.Duration(d).String() }
