package feed

import (
	"html"
	"testing"
	"time"
)

// The expected timestamps come from oracle/feed.php on FreshRSS 1.30.1
// and 1.31.0 in UTC, using input cases from the Miniflux 2.3.6 date tests.
func TestAdditionalFreshRSSDates(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  int64
	}{
		{"Wed Feb 10 22:46:00 UTC 2021", 1612997160},
		{"Wed Feb 10 22:46:00 +0100 2021", 1612993560},
		{"1985-04-12t23:20:50.52z", 482196050},
		{"Mon, 09 Apr 2018, 16:04", 1523289840},
		{"Tue 16 Feb 2016, 23:16:00 EDT", 1455678960},
		{"Tue, Feb 16 2016 23:16:00 EDT", 1455678960},
		{"2020-11-08T16:20:00-05:00Z", 1604870400},
		{"Friday 06 November 2020", 1604620800},
		{"Mon, November 16, 2020, 11:12 PM EST", 1605586320},
		{"Mon, 16th Nov 2020 13:16:28 GMT", 1605532588},
		{"Nov. 2020", 1604188800},
		{"26 Sep 2022 GMT", 1664150400},
		{"Fri, 23rd Jun 2023 09:32:20 GMT", 1687512740},
		{"Sat, Oct 28 2023 08:28:28 PM", 1698524908},
		{"10/30/23 21:55:58", 1698702958},
		{"30.10.23", 1698624000},
		{"Tue, Feb 16 2016 23:16:00 -700", 1455689760},
		{"Nov. 16, 2020, 10:57 a.m.", 1605524220},
		{"Jan. 4, 2016, 12:37 p.m.", 1451911020},
		{"Jan. 4, 2016, 1:37 p.m.", 1451914620},
		{"Jan. 4, 2016, 01:37 p.m.", 1451914620},
		{"Jan. 4, 2016, 12:37 a.m.", 1451867820},
		{"November 16, 2020, 3:04 a.m.", 1605495840},
		{"November 16, 2020, 3:04 p.m.", 1605539040},
		{"1985-04-12T23:20:50.52Z", 482196051},
		{"1520932969", 0},
		{"Fri, 31 Mar 2023 20:19:00 America/Los_Angeles", 1680293940},
		{"Friday, December 22, 2017 - 3:09pm", 0},
		{"Thu, 29 Oct 2020 07:36:03 GMT-07:00", 1603956963},
		{"mar., 01 déc. 2020 16:11:02 +0000", 0},
		{"01/02/2024", 1704153600},
	} {
		t.Run(tc.input, func(t *testing.T) {
			checkPublicationDate(t, tc.input, time.UTC, tc.want)
		})
	}
	checkPublicationDate(t, "Jan. 4, 2016, 1:37 p.m.", time.FixedZone("UTC+3", 3*3600), 1451903820)
}

func checkPublicationDate(t *testing.T, value string, location *time.Location, want int64) {
	t.Helper()
	doc := "<rss version=\"2.0\"><channel><title>Example</title><item><title>A</title><pubDate>" + html.EscapeString(value) + "</pubDate></item></channel></rss>"
	parsed, err := Parse([]byte(doc), Options{Location: location})
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Items) != 1 {
		t.Fatalf("Parse(%q) returned %d items, want one", value, len(parsed.Items))
	}
	if got := parsed.Items[0].Published; got != want {
		t.Errorf("Parse(%q) published = %d, want %d", value, got, want)
	}
}
