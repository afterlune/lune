package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/afterlune/lune/app/internal/host/tool"
)

type Input struct {
	Invocation string
	Revision   uint64
	Text       string
	Resize     *tool.TerminalSize
}

func (i Input) Valid() bool {
	return i.Invocation != "" && i.Revision > 0 && ((i.Text != "" && len(i.Text) <= 4096 && i.Resize == nil) || (i.Text == "" && i.Resize != nil && i.Resize.Valid()))
}

// Use the already opened private directory to stay below sockaddr_un's
// path limit even for deeply nested state roots.
func controlPath(dir *os.File) string { return fmt.Sprintf("/proc/self/fd/%d/control", dir.Fd()) }

func (h Handle) Send(ctx context.Context, action Input) error {
	if !action.Valid() {
		return errors.New("invalid terminal action")
	}
	dir, err := os.Open(h.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	c, err := new(net.Dialer).DialContext(ctx, "unix", controlPath(dir))
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if err = ctx.Err(); err != nil {
		return err
	}
	var outcome string
	if json.NewEncoder(c).Encode(action) != nil || json.NewDecoder(c).Decode(&outcome) != nil || outcome == "unknown" {
		return fmt.Errorf("%w: terminal input was not acknowledged", tool.ErrOutcomeUnknown)
	}
	if outcome != "" {
		return errors.New(outcome)
	}
	return nil
}
