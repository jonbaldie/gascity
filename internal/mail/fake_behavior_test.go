package mail

import (
	"errors"
	"testing"
)

func TestNewFailFakeRejectsOperations(t *testing.T) {
	p := NewFailFake()
	if _, err := p.Send("alice", "bob", "subject", "body"); err == nil {
		t.Fatal("NewFailFake.Send() error = nil, want provider error")
	}
	if _, err := p.Get("missing"); err == nil {
		t.Fatal("NewFailFake.Get() error = nil, want provider error")
	}
}

func TestFakeNotFoundErrorsWrapSentinel(t *testing.T) {
	p := NewFake()
	if _, err := p.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing error = %v, want ErrNotFound", err)
	}
	if _, err := p.Read("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Read missing error = %v, want ErrNotFound", err)
	}
	if err := p.Archive("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Archive missing error = %v, want ErrNotFound", err)
	}
}

func TestFakeReplyPreservesMessageFields(t *testing.T) {
	p := NewFake()
	original, err := p.Send("alice", "bob", "original", "body")
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	reply, err := p.Reply(original.ID, "bob", "reply subject", "reply body")
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if reply.ID == "" || reply.ID == original.ID {
		t.Fatalf("reply ID = %q, want a distinct non-empty ID", reply.ID)
	}
	if reply.From != "bob" || reply.To != "alice" || reply.Subject != "reply subject" || reply.Body != "reply body" {
		t.Fatalf("reply fields = %#v, want sender, recipient, subject, and body preserved", reply)
	}
	if reply.ThreadID != original.ThreadID || reply.ReplyTo != original.ID {
		t.Fatalf("reply threading = (thread %q, reply_to %q), want (%q, %q)", reply.ThreadID, reply.ReplyTo, original.ThreadID, original.ID)
	}
}

func TestFakeCountTracksUnreadMessages(t *testing.T) {
	p := NewFake()
	first, err := p.Send("alice", "bob", "first", "one")
	if err != nil {
		t.Fatalf("Send first: %v", err)
	}
	if _, err := p.Send("alice", "bob", "second", "two"); err != nil {
		t.Fatalf("Send second: %v", err)
	}
	if _, err := p.Read(first.ID); err != nil {
		t.Fatalf("Read first: %v", err)
	}
	total, unread, err := p.Count("bob")
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if total != 2 || unread != 1 {
		t.Fatalf("Count = (%d, %d), want (2, 1)", total, unread)
	}
}
