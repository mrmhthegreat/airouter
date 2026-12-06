package rag

import (
	"context"
	"strings"
	"testing"
)

func TestVerifyAnswer(t *testing.T) {
	src := []string{"Delivery in Kinshasa costs 15 dollars.", "Returns are accepted within 7 days. Orders over 1,500 dollars ship free."}
	cases := []struct {
		name, answer, reason string
		pass                 bool
	}{
		{"ok", "Delivery costs 15 dollars [1].", "", true},
		{"no number, cited", "Yes, we deliver there [1].", "", true},
		{"two sources", "15 dollars [1]. Returns within 7 days [2].", "", true},
		{"wrong number", "Delivery costs 25 dollars [1].", "number not in the cited sources", false},
		{"number only in an uncited source", "Delivery costs 7 dollars [1].", "number not in the cited sources", false},
		{"no citation", "Delivery costs 15 dollars.", "no citation", false},
		{"unknown source", "Delivery costs 15 dollars [3].", "cites a source that was not given: [3]", false},
		{"15 is not inside 150", "Delivery costs 150 dollars [1].", "number not in the cited sources", false},
		{"thousand separator", "Free shipping over 1500 dollars [2].", "", true},
		{"the [n] marker is not a fact", "Returns within 7 days [2].", "", true},
	}
	for _, c := range cases {
		v := VerifyAnswer(c.answer, src)
		if v.Passed != c.pass || (c.reason != "" && v.Reason != c.reason) {
			t.Errorf("%s: %+v", c.name, v)
		}
	}
}

func TestUnsupportedNumbersReportsThem(t *testing.T) {
	got := UnsupportedNumbers("Price 20 and 45, again 20.", "Price 45.")
	if len(got) != 1 || got[0] != "20" {
		t.Fatalf("%v", got)
	}
	if !NumbersGrounded("It opens at 9:30.", "Opening time 9:30 daily") {
		t.Fatal("times must compare as whole tokens")
	}
}

func TestAskVerifyReplacesBadAnswer(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, _ = e.svc.CreateKB(ctx, "acme", CreateOptions{Name: "docs"})
	mustIngest(t, e, "acme", "docs", "holiday.md", []byte(policy))
	ask := func(reply string, verify bool) *AskResult {
		e.chat.mu.Lock()
		e.chat.reply = reply
		e.chat.mu.Unlock()
		res, err := e.svc.Ask(ctx, "acme", AskRequest{KB: "docs", Question: "how many days of annual leave", Verify: verify, NoHistory: true})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	good := ask("Employees get twenty five days [1].", true)
	if good.Verified == nil || !good.Verified.Passed || good.RejectedAnswer != "" || !strings.Contains(good.Answer, "twenty five") {
		t.Fatalf("%+v", good)
	}
	bad := ask("Employees get 30 days of leave [1].", true)
	if bad.Verified == nil || bad.Verified.Passed || bad.RejectedAnswer == "" || strings.Contains(bad.Answer, "30") {
		t.Fatalf("an invented number must be replaced: %+v", bad)
	}
	if len(bad.Verified.UnsupportedNumbers) != 1 || bad.Verified.UnsupportedNumbers[0] != "30" {
		t.Fatalf("%+v", bad.Verified)
	}
	// verification is off unless asked for
	off := ask("Employees get 30 days of leave [1].", false)
	if off.Verified != nil || !strings.Contains(off.Answer, "30") {
		t.Fatalf("%+v", off)
	}
	// custom fallback
	e.chat.mu.Lock()
	e.chat.reply = "No idea."
	e.chat.mu.Unlock()
	res, _ := e.svc.Ask(ctx, "acme", AskRequest{KB: "docs", Question: "how many days of annual leave", Verify: true, VerifyFallback: "Let me check with a colleague.", NoHistory: true})
	if res.Answer != "Let me check with a colleague." || res.Verified.Reason != "no citation" {
		t.Fatalf("%+v", res)
	}
}
