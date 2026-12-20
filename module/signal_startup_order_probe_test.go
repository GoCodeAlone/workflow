package module

import (
	"strings"
	"testing"
)

func TestGeneratedMainSubscribesBeforeServing(t *testing.T) {
	for _, embed := range []bool{true, false} {
		code := (&BuildBinaryStep{embedConfig: embed}).generateMainGo()
		last := -1
		for _, op := range []string{
			"signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)",
			"engine.Start(ctx)",
			"<-sigCh",
			"\tcancel()",
			"engine.Stop(context.Background())",
		} {
			pos := strings.Index(code, op)
			if pos <= last {
				t.Errorf("embed_config=%t: missing or out-of-order %q", embed, op)
				break
			}
			last = pos
		}
	}
}
