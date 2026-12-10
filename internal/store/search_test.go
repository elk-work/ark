package store

import (
	"context"
	"testing"
)

func TestSearchHyphenatedTerms(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, "Compare sign-in providers and write the recommendation", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTask(ctx, "Compare sign providers in the recommendation", ""); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"sign-in", "sign-in providers", "providers sign-in", "sign-in AND providers",
		"sign-in OR missing", "sign-in NOT missing", "(sign-in)", "title:sign-in",
		`"sign-in"`, `"sign-in" providers`, "sign-in*", "NEAR(sign-in providers, 3)",
		"-body:sign-in", "{title body}:sign-in", "sign-in + providers",
		`"sign""in"`,
	} {
		t.Run(query, func(t *testing.T) {
			hits, err := s.Search(ctx, query, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(hits) != 1 || hits[0].RecordID != task.ID {
				t.Fatalf("hits = %+v, want task %s", hits, task.ID)
			}
		})
	}
	for _, query := range []string{"sign-in AND missing", "sign-in NOT providers", "body:sign-in"} {
		hits, err := s.Search(ctx, query, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 0 {
			t.Errorf("search %q: got %+v, want no hits", query, hits)
		}
	}
	hits, err := s.Search(ctx, "sign in", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("space-separated query: got %d hits, want 2", len(hits))
	}
}
