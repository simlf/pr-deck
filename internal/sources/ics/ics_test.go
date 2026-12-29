package ics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const feed = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" +
	"BEGIN:VEVENT\r\nSUMMARY:Team holiday\r\nDTSTART;VALUE=DATE:20261111\r\nDTEND;VALUE=DATE:20261112\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nSUMMARY:Long break\r\nDTSTART;VALUE=DATE:20261224\r\nDTEND;VALUE=DATE:20261227\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nSUMMARY:Timed\r\nDTSTART:20260501T090000Z\r\nEND:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func TestParse(t *testing.T) {
	got, err := Parse(strings.NewReader(feed))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"2026-05-01", "2026-11-11", "2026-12-24", "2026-12-25", "2026-12-26"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestLoadHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(feed))
	}))
	defer srv.Close()
	got, err := Load(context.Background(), srv.Client(), srv.URL+"/team.ics")
	if err != nil || len(got) != 5 {
		t.Fatalf("Load = %v, %v", got, err)
	}
}

// A feed that fails must say so, not read as a team without holidays. An expired
// private link often answers 200 with a sign-in page, and the link is a secret.
func TestLoadFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<!doctype html>\n<title>Sign in</title>\n"))
	}))
	link := srv.URL + "/private-4f1c/basic.ics"
	if got, err := Load(context.Background(), srv.Client(), link); err == nil {
		t.Errorf("a sign-in page read as a calendar with %d holidays", len(got))
	}
	srv.Close()
	_, rest, _ := strings.Cut(link, "://")
	for _, src := range []string{link, " " + link, "HTTP://" + rest, "webcals://" + rest, rest} {
		_, err := Load(context.Background(), srv.Client(), src)
		if err == nil || strings.Contains(err.Error(), "private-4f1c") {
			t.Errorf("unreachable feed %q: %v", src, err)
		} else if src != rest && strings.Contains(err.Error(), "file") {
			t.Errorf("link %q read as a file: %v", src, err)
		}
	}
}
