package op

import (
	"net"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/model"
)

func TestChannelURLPrivateTestPreference(t *testing.T) {
	ctx := setupSiteOpTestDB(t)
	ch := &model.Channel{
		Name: "private-test", Enabled: true, AllowPrivateTest: true, URLFailover: true,
		BaseUrls: []model.BaseUrl{{URL: "http://10.10.10.2/v1"}, {URL: "http://10.10.10.3/v1"}},
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "fixture"}},
	}
	if err := ChannelCreate(ch, ctx); err != nil {
		t.Fatal(err)
	}
	if !channelRowInDB(t, ctx, ch.ID).AllowPrivateTest {
		t.Fatal("private test preference missing on create")
	}
	ch.Lines.Failed(ch.Lines.Current(), time.Now())
	for _, tc := range []struct {
		update model.ChannelUpdateRequest
		want   bool
	}{
		{model.ChannelUpdateRequest{Name: new("renamed")}, true},
		{model.ChannelUpdateRequest{AllowPrivateTest: new(false)}, false},
		{model.ChannelUpdateRequest{AllowPrivateTest: new(true)}, true},
	} {
		tc.update.ID = ch.ID
		updated, err := ChannelUpdateManual(&tc.update, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if updated.AllowPrivateTest != tc.want || channelRowInDB(t, ctx, ch.ID).AllowPrivateTest != tc.want {
			t.Fatalf("expected stored and cached preference %v", tc.want)
		}
		if updated.ActiveURLIndex != 1 || updated.Lines != ch.Lines {
			t.Fatal("manual test preference reset the active backup")
		}
	}
}

func TestChannelURLPrivateAddressScope(t *testing.T) {
	for _, host := range []string{"10.10.10.2", "172.16.1.2", "192.168.0.2", "fd12::2"} {
		ip := net.ParseIP(host)
		if err := ValidateTestTargetIP(ip, ip); err != nil {
			t.Errorf("explicit %s: %v", host, err)
		}
		if err := ValidateTestTargetIP(ip, net.ParseIP("10.10.10.3")); err != ErrPrivateTestTarget {
			t.Errorf("other selected address allowed %s: %v", host, err)
		}
		if err := ValidateTestTargetHost(t.Context(), host); err != ErrPrivateTestTarget {
			t.Errorf("proxy pool policy for %s: %v", host, err)
		}
	}
}
