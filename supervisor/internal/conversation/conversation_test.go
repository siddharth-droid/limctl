package conversation

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRetentionIsBounded(t *testing.T) {
	s := New(nil, nil)
	a := s.For("a")
	for i := range maxItems + 50 {
		a.Say(fmt.Sprint(i), Assistant, "x")
	}
	if g := s.Get("a"); len(g.Items) != maxItems || !g.Trimmed || g.Items[0].ID != "50" {
		t.Fatalf("items %d trimmed %v", len(g.Items), g.Trimmed)
	}
	big := strings.Repeat("é", maxText)
	a.Say("big", Assistant, big)
	g := s.Get("a")
	last := g.Items[len(g.Items)-1]
	if len(last.Text) > maxText || !last.Clipped || !utf8.ValidString(last.Text) {
		t.Fatalf("clip: %d bytes, valid %v", len(last.Text), utf8.ValidString(last.Text))
	}
	for i := range 40 {
		a.Say(fmt.Sprint("b", i), Assistant, big)
	}
	if s.logs["a"].bytes > maxPerSession {
		t.Fatalf("session holds %d bytes", s.logs["a"].bytes)
	}
	// The quietest session gives way first.
	for n := range 20 {
		for i := range 20 {
			s.For(fmt.Sprint("s", n)).Say(fmt.Sprint(i), Assistant, big)
		}
	}
	if s.bytes > maxTotal || len(s.Get("a").Items) != 0 || len(s.Get("s19").Items) == 0 {
		t.Fatalf("total %d, a has %d", s.bytes, len(s.Get("a").Items))
	}
	sum := 0
	for _, l := range s.logs {
		for _, it := range l.items {
			sum += it.size()
		}
	}
	if sum != s.bytes {
		t.Fatalf("accounting drifted: %d counted, %d held", s.bytes, sum)
	}
}

func TestSavingIsOptInRedactedAndReversible(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	open := func() (*Store, *History) {
		h, err := OpenHistory(path)
		if err != nil {
			t.Fatal(err)
		}
		return New(h, func(err error) { t.Error(err) }), h
	}
	onDisk := func(s string) bool {
		b, _ := os.ReadFile(path)
		return strings.Contains(string(b), s)
	}
	const secret = "ghp_abcdefghijklmnopqrstuvwxyz0123"

	s, h := open()
	if h.SaveByDefault() {
		t.Fatal("saving must be off by default")
	}
	s.For("a").Say("1", User, "private words "+secret)
	if onDisk("private words") {
		t.Fatal("written without consent")
	}
	if err := s.SetSaved(context.Background(), "a", true); err != nil {
		t.Fatal(err)
	}
	s.For("a").Say("2", Assistant, "later words")
	s.For("b").Say("1", User, "other session")
	if !onDisk("private words") || !onDisk("later words") || onDisk("other session") || onDisk(secret) {
		t.Fatal("wrong content on disk")
	}
	if !strings.Contains(s.Get("a").Items[0].Text, secret) {
		t.Fatal("the live view should show what was said")
	}
	_ = h.Close()

	s, h = open()
	if g := s.Get("a"); len(g.Items) != 2 || !g.Saved || g.Items[1].Text != "later words" {
		t.Fatalf("after restart: %+v", g)
	}
	if len(s.Get("b").Items) != 0 {
		t.Fatal("unsaved session came back")
	}
	if err := s.SetSaved(context.Background(), "a", false); err != nil {
		t.Fatal(err)
	}
	if onDisk("private words") || onDisk("later words") {
		t.Fatal("deleted conversation is still readable in the file")
	}
	if g := s.Get("a"); len(g.Items) != 2 || g.Saved {
		t.Fatal("the copy in memory should remain")
	}
	_ = h.Close()
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestSettleDistinguishesCutShortFromFinished(t *testing.T) {
	s := New(nil, nil)
	r := s.For("a")
	r.Update("m", Assistant, func(i *Item) { i.Text = "half" })
	r.Update("t", ToolCall, func(i *Item) { i.Tool.Files = []File{{Path: "/f", Action: "modify", State: Proposed}} })
	r.Settle(false)
	if g := s.Get("a").Items; g[0].Status != Interrupted || g[1].Status != Streaming {
		t.Fatalf("%+v", g)
	}
	r.Settle(true)
	if g := s.Get("a").Items[1]; g.Tool.Status != "unknown" || g.Tool.Files[0].State != Unknown {
		t.Fatalf("%+v", g.Tool)
	}
	var none *Recorder
	none.Say("x", User, "ignored")
	none.Settle(true)
}
