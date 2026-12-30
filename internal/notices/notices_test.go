// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notices

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var racknerd = Provider{ID: "racknerd", Name: "RackNerd", Match: regexp.MustCompile(`(?i)maintenance|migration`), Ignore: regexp.MustCompile(`(?i)website|client area`),
	Node: regexp.MustCompile(`\b(?:7950X)?(?:DC\d\d)?(?:ASH|NYRN|CHI|LA|SJ)\d{2,4}(?:KVM)?\b`),
	Locations: map[string]*regexp.Regexp{"ashburn": regexp.MustCompile(`Ashburn|\bASH\d`), "new-york": regexp.MustCompile(`New York|\bNYRN\d`),
		"chicago": regexp.MustCompile(`Chicago|\bCHI\d`), "los-angeles": regexp.MustCompile(`Los Angeles|DC\d\dLA\d`)}}

var contabo = Provider{ID: "contabo", Name: "Contabo", Match: regexp.MustCompile(`(?i)maintenance`),
	Locations: map[string]*regexp.Regexp{"uk": regexp.MustCompile(`UK 1|United Kingdom`), "us-east": regexp.MustCompile(`US[ -]East`)}}

func feed(t *testing.T, name string) []Entry {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	es, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func find(t *testing.T, ns []Notice, title string) Notice {
	t.Helper()
	for _, n := range ns {
		if strings.Contains(n.Title, title) {
			return n
		}
	}
	t.Fatalf("no notice %q in %d", title, len(ns))
	return Notice{}
}

func TestContabo(t *testing.T) {
	raw, _ := os.ReadFile("testdata/contabo.xml")
	if !strings.Contains(string(raw), "VPS & VDS") {
		t.Fatal("the saved feed no longer has the bare & this test is about")
	}
	ns := Judge(contabo, []Host{{Name: "daedalus", Location: "us-east"}, {Name: "prometheus"}}, feed(t, "contabo.xml"))
	n := find(t, ns, "Security maintenance")
	if len(n.IDs) != 2 || len(n.Updates) != 1 {
		t.Errorf("the doubled entry is %d entries with %d updates, want one notice of 2 with 1", len(n.IDs), len(n.Updates))
	}
	if !slices.Equal(n.Hosts, []string{"daedalus", "prometheus"}) || n.Unsure == "" {
		t.Errorf("a notice naming no location is for %v (%q), want every host", n.Hosts, n.Unsure)
	}
	if want := time.Date(2026, 12, 29, 17, 0, 0, 0, time.UTC); !n.Start.Equal(want) {
		t.Errorf("start %v, want %v", n.Start, want)
	}
	if n.Finished {
		t.Error(`"will not be completed today" was taken for finished`)
	}
	if !n.Urgent(n.Updated) || !n.Current(n.Updated) {
		t.Error("work starting within the hour is not urgent and current")
	}
	for _, n := range ns {
		if strings.Contains(n.Title, "UK 1") && (!n.Finished || slices.Contains(n.Hosts, "daedalus")) {
			t.Errorf("the UK notice: finished %v, hosts %v", n.Finished, n.Hosts)
		}
		if strings.Contains(n.Title, "Advisory") || strings.Contains(n.Title, "Object Storage") {
			t.Errorf("%q is not maintenance", n.Title)
		}
	}
}

func TestRackNerd(t *testing.T) {
	hosts := []Host{{Name: "atlas", Location: "ashburn"}, {Name: "heracles", Location: "new-york"}, {Name: "iolaus", Location: "new-york", Node: "NYRN353KVM"}, {Name: "other", Location: "new-york", Node: "NYRN100KVM"}}
	ns := Judge(racknerd, hosts, feed(t, "racknerd.xml"))
	for title, want := range map[string][]string{
		"Ashburn Datacenter": {"atlas"},
		"NYRN351KVM":         {"heracles", "iolaus"}, // one host's node is not known, one is named, one is not
		"CVE-2026-99999":     {"atlas", "heracles", "iolaus", "other"},
	} {
		n := find(t, ns, title)
		if !slices.Equal(n.Hosts, want) {
			t.Errorf("%s: hosts %v, want %v", n.Title, n.Hosts, want)
		}
		if !n.Finished {
			t.Errorf("%s: not finished", n.Title)
		}
	}
	for _, n := range ns {
		for _, no := range []string{"Los Angeles", "Chicago", "Website", "SJ197KVM"} {
			if strings.Contains(n.Title, no) {
				t.Errorf("%q can touch none of the hosts, but is for %v", n.Title, n.Hosts)
			}
		}
	}
}

func TestUnreadable(t *testing.T) {
	good := `<feed xmlns="http://www.w3.org/2005/Atom"><entry><id>1</id><title>A &amp; B & C</title><updated>2026-12-01T00:00:00Z</updated></entry></feed>`
	es, err := Parse([]byte(good))
	if err != nil || es[0].Title != "A & B & C" {
		t.Fatalf("%v %v", es, err)
	}
	for name, s := range map[string]string{
		"empty":      "",
		"html":       "<!doctype html><html><body>Just a moment...</body></html>",
		"cut off":    good[:len(good)-12],
		"no entries": `<feed xmlns="http://www.w3.org/2005/Atom"></feed>`,
		"no date":    strings.Replace(good, "2026-12-01T00:00:00Z", "soon", 1),
		"broken":     strings.Replace(good, "</title>", "", 1),
	} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("%s: read as a feed: no news from it would look like no maintenance", name)
		}
	}
}

func TestPlainText(t *testing.T) {
	if got := plain("<p>One<br>two&nbsp; three</p><script>x</script>\u202e<b>four</b>\x07"); got != "One\ntwo three\nxfour" {
		t.Errorf("%q", got)
	}
}

func TestFinished(t *testing.T) {
	for u, want := range map[string]bool{
		"This is now resolved. If you are still experiencing any issues please open a support ticket.": true,
		"Scheduled maintenance is now complete.":                                                       true,
		"SERVICES RESTORED: All affected nodes are now back online.":                                   true,
		"it will not be completed today":                                                               false,
		"All nodes are back online, with the exception of CHI103KVM.":                                  false,
		"Maintenance is about to commence.":                                                            false,
		"We will update once the work is completed":                                                    false,
		"As this maintenance is now completed, we will follow up on CHI103KVM separately.":             true,
	} {
		if got := finished(Notice{Updates: []string{u}}); got != want {
			t.Errorf("%q: finished %v, want %v", u, got, want)
		}
	}
	if finished(Notice{Updates: []string{"Maintenance is now complete.", "The maintenance is extended: the work will resume at 22:00 CET."}}) {
		t.Error("work that goes on again counts as finished")
	}
}

func TestWindow(t *testing.T) {
	written := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	for text, want := range map[string][2]string{
		"on Friday, November 13, from 11:00 AM to 12:00 PM Pacific Time": {"2026-11-13T19:00:00Z", "2026-11-13T20:00:00Z"},
		"January 4 from 23:00 to 01:00 UTC":                              {"2027-01-04T23:00:00Z", "2027-01-05T01:00:00Z"},
		"30 December 2026, 9:30 - 10:00 PM ET":                           {"2026-12-31T02:30:00Z", "2026-12-31T03:00:00Z"},
		"Start: 18:00 CET (17:00 UTC)":                                   {"2026-12-29T17:00:00Z", ""},
		"at 25:99 UTC":                                                   {"", ""},
		"at 18:00":                                                       {"", ""},
	} {
		s, e := window(text, written)
		for i, got := range []time.Time{s, e} {
			g := ""
			if !got.IsZero() {
				g = got.UTC().Format(time.RFC3339)
			}
			if g != want[i] {
				t.Errorf("%q: time %d is %q, want %q", text, i, g, want[i])
			}
		}
	}
}

// A new time, an extension and the end each add something to tell; a plain "still working" does not.
func TestMarks(t *testing.T) {
	base := Entry{ID: "1", Title: "Maintenance", Text: "Starts 18:00 CET.", Updated: time.Now()}
	of := func(e Entry) []string { return Judge(contabo, []Host{{Name: "a"}}, []Entry{e})[0].Marks }
	first := of(base)
	same, longer, moved := base, base, base
	same.Updates = []string{"We are still working through the servers."}
	longer.Updates = []string{"This takes longer than expected."}
	moved.Text = "Starts 20:00 CET."
	if !slices.Equal(of(same), first) {
		t.Error("an update without news is told again")
	}
	if slices.Equal(of(longer), first) || slices.Equal(of(moved), first) {
		t.Error("a longer or moved window is not told")
	}
}
