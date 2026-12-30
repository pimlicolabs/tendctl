package agent

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

func TestRequest(t *testing.T) {
	in, controller := io.Pipe()
	defer in.Close()
	defer controller.Close()
	ctx, replies := whileOpen(t.Context(), in)
	var out bytes.Buffer
	const address = "exec.login"
	// A sudo password can itself be valid JSON.
	if _, err := io.WriteString(controller, `{"address":"exec.login","values":{"stdin":"wrong"}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("key\n\x00", 20000)
	if err := (Reply{Address: address, Values: map[string]string{"stdin": key}}).Write(controller); err != nil {
		t.Fatal(err)
	}
	got, err := request(ctx, &out, replies, address)
	if err != nil || got["stdin"] != key || out.String() != "{\"request\":\"exec.login\"}\n" {
		t.Fatalf("request %q: %v", out.String(), err)
	}
	for _, r := range []Reply{
		{Address: address, Error: "no key"},
		{Address: "exec.other", Values: map[string]string{"stdin": key}},
	} {
		if err := r.Write(controller); err != nil {
			t.Fatal(err)
		}
		if got, err := request(ctx, &out, replies, address); err == nil || got != nil {
			t.Fatal("accepted an error or a reply for another command")
		}
	}
	controller.Close()
	if _, err := request(ctx, &out, replies, address); err != ErrInputEnded {
		t.Fatalf("after disconnect: %v", err)
	}
}

func TestWhileOpen(t *testing.T) {
	in, controller := io.Pipe()
	ctx, _ := whileOpen(context.Background(), in)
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
