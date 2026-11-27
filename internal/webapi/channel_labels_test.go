package webapi

import (
	"net/http/httptest"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

func TestMonitoredChannelLabelsPreserveBothNames(t *testing.T) {
	peers, err := mtproto.NewPeerCache("")
	if err != nil {
		t.Fatal(err)
	}
	for _, peer := range []mtproto.CachedPeer{
		{Kind: mtproto.PeerKindChannel, RawID: 1234567890, MarkedID: -1001234567890, Username: "ExampleNews", Title: "ExampleNews"},
		{Kind: mtproto.PeerKindChannel, RawID: 1234567891, MarkedID: -1001234567891, Title: "Private channel"},
	} {
		if err := peers.Put(peer); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{deps: Deps{BotClient: mtproto.NewClient(mtproto.WithPeerCache(peers))}}
	r := httptest.NewRequest("GET", "/api/channels", nil)
	want := map[string]monitoredChannelLabel{
		"https://t.me/c/1234567890/42": {chatID: -1001234567890, username: "ExampleNews", title: "ExampleNews"},
		"https://t.me/examplenews":     {chatID: -1001234567890, username: "ExampleNews", title: "ExampleNews"},
		"-1001234567891":               {chatID: -1001234567891, title: "Private channel"},
		"1234567892":                   {chatID: -1001234567892},
	}
	var refs []string
	for ref := range want {
		refs = append(refs, ref)
	}
	got := s.monitoredChannelLabels(r, refs)
	for ref, label := range want {
		if got[ref] != label {
			t.Errorf("label for %s = %+v, want %+v", ref, got[ref], label)
		}
	}
}
