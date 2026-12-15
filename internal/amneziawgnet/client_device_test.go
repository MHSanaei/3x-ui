package amneziawgnet

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"

	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
)

// clientDeviceTestInstance builds a minimal valid client instance with one
// peer and a non-zero keepalive -- the exact shape the outbound form seeds.
func clientDeviceTestInstance(t *testing.T) amneziawg.OutboundInstance {
	t.Helper()
	priv, pub, err := wgutil.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	return amneziawg.OutboundInstance{
		Tag:        "awg-out-test",
		Address:    []string{"10.8.0.2/32"},
		MTU:        1420,
		PrivateKey: priv,
		Peers: []amneziawg.OutboundPeer{{
			PublicKey:  pub,
			AllowedIPs: []string{"0.0.0.0/0", "::/0"},
			Endpoint:   "203.0.113.7:51820",
			KeepAlive:  25,
		}},
	}
}

func TestBuildClientUAPIConfig_KeepAliveKeyIsValidUAPIPeerKey(t *testing.T) {
	inst := clientDeviceTestInstance(t)
	conf, err := buildClientUAPIConfig(inst, DeviceOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := "persistent_keepalive_interval=25\n"
	if !strings.Contains(conf, want) {
		t.Fatalf("UAPI config missing %q:\n%s", want, conf)
	}
	if strings.Contains(conf, "persistent_keepalive_seconds") {
		t.Fatalf("UAPI config contains invalid peer key persistent_keepalive_seconds:\n%s", conf)
	}
}

func TestBuildClientUAPIConfig_ZeroKeepAliveOmitsLine(t *testing.T) {
	inst := clientDeviceTestInstance(t)
	inst.Peers[0].KeepAlive = 0
	conf, err := buildClientUAPIConfig(inst, DeviceOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(conf, "persistent_keepalive") {
		t.Fatalf("zero KeepAlive must not emit a keepalive line:\n%s", conf)
	}
}

// amneziawg-go reads an absent UAPI line as "keep the current value", and
// ensureLocked reconfigures in place, so a cleared key must be sent as zero.
func TestBuildClientUAPIConfig_ClearedHeaderProtectionKeyIsSentAsZero(t *testing.T) {
	inst := clientDeviceTestInstance(t)
	inst.Obfuscation = amneziawg.Obfuscation31{S1: 20, S2: 20, S3: 20, S4: 20}

	key, err := wgutil.GenerateWireguardPSK()
	if err != nil {
		t.Fatal(err)
	}
	withKey, err := buildClientUAPIConfig(inst, DeviceOptions{HeaderProtectionKey: key})
	if err != nil {
		t.Fatal(err)
	}
	keyHex, err := wgutil.KeyToHex(key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(withKey, "header_protection_key="+keyHex+"\n") {
		t.Fatalf("a set key must be emitted verbatim, got:\n%s", withKey)
	}

	cleared, err := buildClientUAPIConfig(inst, DeviceOptions{})
	if err != nil {
		t.Fatal(err)
	}
	zero := "header_protection_key=" + strings.Repeat("0", 64) + "\n"
	if !strings.Contains(cleared, zero) {
		t.Fatalf("an unset key must be emitted as the all-zero key, got:\n%s", cleared)
	}
}

// A template outbound keeps ranges as typed; amneziawg-go's UintRange.FromString has
// no whitespace tolerance, so "100 - 800" failed IpcSet and the outbound never came up.
func TestSpacedOutboundRangesApplyToTheDevice(t *testing.T) {
	inst := clientDeviceTestInstance(t)
	raw, err := json.Marshal(map[string]any{
		"protocol": "amneziawg",
		"tag":      inst.Tag,
		"settings": map[string]any{
			"secretKey": inst.PrivateKey, "address": inst.Address,
			"jc": 4, "jmin": 40, "jmax": 70, "s1": 20, "s2": 30, "s3": 20, "s4": 20,
			"h1": "100 - 800", "h2": "900 ", "h3": " 1700-2400", "h4": "   ",
			"contentPaddingAddition": "8 - 16", "rekeyAfterTime": "110 - 140",
			"rekeyTimeout": "5 -7", "rejectAfterTime": "190- 250",
			"keepaliveTimeout": " 10-15 ", "maxHandshakeAttempts": "20 - 30",
			"peers": []map[string]any{{
				"publicKey": inst.Peers[0].PublicKey, "allowedIPs": inst.Peers[0].AllowedIPs,
				"endpoint": inst.Peers[0].Endpoint,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := amneziawg.ValidateAmneziaWGOutbound(inst.Tag, raw); err != nil {
		t.Fatalf("the template save path must accept these values: %v", err)
	}
	got, ok := amneziawg.InstanceFromOutbound(inst.Tag, raw)
	if !ok {
		t.Fatal("InstanceFromOutbound refused the outbound")
	}
	o := got.Obfuscation
	opts := DeviceOptions{
		ContentPaddingAddition: o.ContentPaddingAddition,
		RekeyAfterTime:         o.RekeyAfterTime,
		RekeyTimeout:           o.RekeyTimeout,
		RejectAfterTime:        o.RejectAfterTime,
		KeepaliveTimeout:       o.KeepaliveTimeout,
		MaxHandshakeAttempts:   o.MaxHandshakeAttempts,
	}
	dev, err := newUnconfiguredClientDevice(got, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	conf, err := buildClientUAPIConfig(got, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := dev.IpcSet(conf); err != nil {
		t.Fatalf("IpcSet: %v", err)
	}
	state, err := dev.IpcGet()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"h1=100-800", "h2=900", "h3=1700-2400", "h4=4", "content_padding_addition=8-16",
		"rekey_after_time=110-140", "rekey_timeout=5-7", "reject_after_time=190-250",
		"keepalive_timeout=10-15", "max_handshake_attempts=20-30",
	} {
		if !strings.Contains(state, want+"\n") {
			t.Errorf("device state lacks %q:\n%s", want, state)
		}
	}
}

// With no explicit MTU the netstack is built from S4, so an S4-only edit must
// move the fingerprint or ensureLocked reconfigures in place and keeps the old.
func TestOutboundFingerprintTracksTheS4DerivedMTU(t *testing.T) {
	tests := []struct {
		name       string
		mtu        int
		wantChange bool
	}{
		{"derived MTU", 0, true},
		{"explicit MTU", 1420, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inst := clientDeviceTestInstance(t)
			inst.MTU = tt.mtu
			inst.Obfuscation.S4 = 12
			before := outboundFingerprint(inst)
			inst.Obfuscation.S4 = 28
			after := outboundFingerprint(inst)
			if changed := before != after; changed != tt.wantChange {
				t.Fatalf("fingerprint changed = %v, want %v (%q -> %q)", changed, tt.wantChange, before, after)
			}
		})
	}
}

// OutboundManager also reconfigures in place, so a cleared field must reach the device too.
func TestBuildClientUAPIConfigClearedFieldsMatchAFreshDevice(t *testing.T) {
	cleared := clientDeviceTestInstance(t)
	_, serverPub, err := wgutil.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	cleared.Peers[0].PublicKey = serverPub
	// No keepalive: the device comes up on its own, and a handshake would move tx_bytes.
	cleared.Peers[0].KeepAlive = 0
	cleared.Obfuscation = amneziawg.Obfuscation31{Jc: 4, Jmin: 40, Jmax: 70, S1: 20, S2: 30, S3: 20, S4: 20}
	set := cleared
	set.Obfuscation.H1, set.Obfuscation.H2, set.Obfuscation.H3, set.Obfuscation.H4 = "100-800", "900", "1000", "1100"
	set.Obfuscation.I1, set.Obfuscation.I3 = "<r 32>", "<t>"
	setOpts := DeviceOptions{
		ContentPaddingAddition: "8-16", RekeyAfterTime: "110-140", RekeyTimeout: "5-7",
		RejectAfterTime: "190-250", KeepaliveTimeout: "10-15", MaxHandshakeAttempts: "20-30",
	}

	render := func(inst amneziawg.OutboundInstance, opts DeviceOptions) string {
		conf, err := buildClientUAPIConfig(inst, opts)
		if err != nil {
			t.Fatal(err)
		}
		return conf
	}
	newDev := func() *Device {
		dev, err := newUnconfiguredClientDevice(cleared, DeviceOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return dev
	}
	edited := stateAfter(t, newDev(), render(set, setOpts), render(cleared, DeviceOptions{}))
	fresh := stateAfter(t, newDev(), render(cleared, DeviceOptions{}))
	if edited != fresh {
		t.Fatalf("clearing the fields in place left the device at\n%s\nwhile a fresh device holds\n%s", edited, fresh)
	}
}
