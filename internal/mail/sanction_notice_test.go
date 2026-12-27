package mail

import (
	"context"
	"strings"
	"testing"
)

func TestSanctionNoticeSaysHowToAppeal(t *testing.T) {
	for _, tc := range []struct {
		name, base string
		n          SanctionNotice
		want, not  string
	}{
		{"ban", "https://vidra.example/", SanctionNotice{Kind: "ban", AppealToken: "a.b+c"}, "https://vidra.example/appeal?token=a.b%2Bc", "sign in and go"},
		{"suspension", "https://vidra.example", SanctionNotice{Kind: "suspension", AppealToken: "tok"}, "https://vidra.example/appeal?token=tok", "Sign in with your password"},
		{"warning", "https://vidra.example", SanctionNotice{Kind: "warning"}, "Account status", "/appeal"},
		{"no public address", "", SanctionNotice{Kind: "ban", AppealToken: "tok"}, "Sign in with your password", "tok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingTransport{}
			if err := notificationComposer(rec, tc.base).SendSanction(context.Background(), "ada@example.test", tc.n); err != nil {
				t.Fatal(err)
			}
			body := rec.msgs[0].Text
			if !strings.Contains(body, tc.want) || strings.Contains(body, tc.not) {
				t.Errorf("body = %s", body)
			}
		})
	}
}
