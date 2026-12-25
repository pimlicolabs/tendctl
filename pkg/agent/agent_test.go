package agent

import (
	"context"
	"io"
	"testing"
)

func TestWhileOpen(t *testing.T) {
	in, controller := io.Pipe()
	ctx := whileOpen(context.Background(), in)
	// The password sudo left does not count.
	if _, err := io.WriteString(controller, "password\n"); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("ended with the input open")
	}
	controller.Close()
	<-ctx.Done()
	if got := context.Cause(ctx); got != ErrInputEnded {
		t.Fatalf("cause: %v", got)
	}
}
