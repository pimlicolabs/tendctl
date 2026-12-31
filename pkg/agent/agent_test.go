package agent

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// A password that sudo did not consume, a graph bigger than the reader's
// buffer and the first reply can all be waiting on the same pipe.
func TestInputAndReply(t *testing.T) {
	var pipe bytes.Buffer
	pipe.WriteString("{\"graph\":{}}\n")
	id := strings.Repeat("key\n\x00", 20000)
	in := Input{Graph: &graph.Graph{}, Import: graph.Import{ID: id}}
	if err := in.Write(&pipe); err != nil {
		t.Fatal(err)
	}
	if err := (Reply{Address: "exec.login"}).Write(&pipe); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(&pipe)
	var got Input
	if err := read(r, &got); err != nil || got.Import.ID != id {
		t.Fatalf("input: %v, got %d bytes", err, len(got.Import.ID))
	}
	ctx, replies := whileOpen(t.Context(), r)
	if _, err := request(ctx, io.Discard, replies, "exec.login"); err != nil {
		t.Fatal(err)
	}
}

func TestIncompleteInput(t *testing.T) {
	for _, s := range []string{"", "password\n", "\x00{", "\x00{\"graph\":{}}"} {
		var in Input
		if err := read(bufio.NewReader(strings.NewReader(s)), &in); err != ErrInputEnded || in.Graph != nil {
			t.Errorf("accepted %q: %v, %v", s, in.Graph, err)
		}
	}
}

func TestRequest(t *testing.T) {
	in, controller := io.Pipe()
	defer in.Close()
	defer controller.Close()
	ctx, replies := whileOpen(t.Context(), bufio.NewReader(in))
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
	ctx, _ := whileOpen(context.Background(), bufio.NewReader(in))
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
