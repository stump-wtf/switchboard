package web

// The SPEC-0039 A2A peer verbs on the grant surfaces, beside the notify-hook verbs: the vend
// wizard's verbs step and the quick vend page offer them in the "Outbound HTTP calls" group, never
// pre-checked and never among the default verb chips, and the OAuth consent screen names what they
// grant. Governing: SPEC-0039 REQ "Peer Registration"; SPEC-0024 REQ-2 "Management Verbs" (the
// same grantable, grouped, never-default rule for verbs that make Switchboard fetch a URL).

import (
	"strings"
	"testing"

	"github.com/stump-wtf/switchboard/internal/mcp"
)

func assertPeerVerbsOffered(t *testing.T, where, body string) {
	t.Helper()
	for _, v := range mcp.A2APeerVerbs() {
		if !strings.Contains(body, `name="verbs" value="`+v+`"`) {
			t.Errorf("%s: %s is not offered", where, v)
		}
		if strings.Contains(body, `value="`+v+`" checked`) {
			t.Errorf("%s: %s is pre-checked; peer verbs are never a default grant", where, v)
		}
		if !strings.Contains(body, "Outbound HTTP calls") || !strings.Contains(body, outboundWarning) {
			t.Errorf("%s: the peer verbs are not under the outbound group's warning copy", where)
		}
	}
}

func TestVendSurfacesOfferPeerVerbs(t *testing.T) {
	h := newTestHandler(t)
	v := testVendStepView("verbs")
	v.VerbOptions = vendVerbOptions()
	v.OutboundVerbOptions = vendOutboundVerbOptions(nil)
	assertPeerVerbsOffered(t, "vend wizard", renderVendPage(t, h, v, false))

	page := renderQuickPage(t, h, &quickVendView{
		ActionURL:           "/endpoints/quick",
		VerbOptions:         vendVerbOptions(),
		OutboundVerbOptions: vendOutboundVerbOptions(nil),
		LifetimePresets:     lifetimePresets,
	})
	assertPeerVerbsOffered(t, "quick vend", page)

	// Not a default, on either surface, and a deliberate choice survives back navigation.
	for _, o := range vendVerbOptions() {
		if strings.Contains(o.Name, "a2a_peer") {
			t.Errorf("default verb chips include %s", o.Name)
		}
	}
	v.OutboundVerbOptions = vendOutboundVerbOptions([]string{"refresh_a2a_peer"})
	body := renderVendPage(t, h, v, false)
	if !strings.Contains(body, `value="refresh_a2a_peer" checked`) || strings.Contains(body, `value="register_a2a_peer" checked`) {
		t.Error("vend wizard: a chosen peer verb did not stay checked alone")
	}
}

func TestConsentNamesPeerVerbs(t *testing.T) {
	got := strings.Join(scopeBullets([]string{"inbox"}, []string{"list_todos", "refresh_a2a_peer", "list_a2a_peers"}), "\n")
	if !strings.Contains(got, "register and manage A2A peers by agent card URL") || !strings.Contains(got, "list_a2a_peers · refresh_a2a_peer") {
		t.Fatalf("consent bullets do not name the peer grant: %q", got)
	}
	if none := strings.Join(scopeBullets([]string{"inbox"}, []string{"list_todos", "create_notify_hook"}), "\n"); strings.Contains(none, "A2A peers") {
		t.Fatalf("consent advertises a peer grant the scope does not hold: %q", none)
	}
	// The SPEC-0018 streaming token earns its own bullet when it is in scope, and only then.
	if stream := strings.Join(scopeBullets([]string{"inbox"}, []string{"create_for", "streaming"}), "\n"); !strings.Contains(stream, "stream A2A task transitions over SSE") {
		t.Fatalf("consent bullets do not name the streaming grant: %q", stream)
	}
	if none := strings.Join(scopeBullets([]string{"inbox"}, []string{"create_for"}), "\n"); strings.Contains(none, "stream A2A task transitions") {
		t.Fatalf("consent advertises a streaming grant the scope does not hold: %q", none)
	}
}
