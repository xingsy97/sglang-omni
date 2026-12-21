//go:build linux

package secrets

import "testing"

func TestLinuxGNOMEKeyringRoundtrip(t *testing.T) {
	if !keyringAvailable() {
		t.Skip("DBUS_SESSION_BUS_ADDRESS or secret-tool not available")
	}
	item := Item{
		Service: "VoxtLinuxIntegrationTest",
		Account: "llm.cuda-test",
		Label:   "Voxt Linux Keyring Test",
	}
	_ = item.Delete()
	t.Cleanup(func() { _ = item.Delete() })

	if !item.Vacant() {
		t.Fatalf("expected item to be vacant before Set")
	}
	if got, err := item.Get(); err != nil || got != "" {
		t.Fatalf("Get before Set = (%q, %v), want (\"\", nil)", got, err)
	}
	if err := item.Set("sk-ubuntu-wayland-12345"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if item.Vacant() {
		t.Fatalf("expected item not vacant after Set")
	}
	if got, err := item.Get(); err != nil || got != "sk-ubuntu-wayland-12345" {
		t.Fatalf("Get after Set = (%q, %v)", got, err)
	}
	if err := item.Set("sk-ubuntu-wayland-updated"); err != nil {
		t.Fatalf("Set overwrite: %v", err)
	}
	if got, err := item.Get(); err != nil || got != "sk-ubuntu-wayland-updated" {
		t.Fatalf("Get after overwrite = (%q, %v)", got, err)
	}
	if err := item.Delete(); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got, err := item.Get(); err != nil || got != "" {
		t.Fatalf("Get after Delete = (%q, %v), want (\"\", nil)", got, err)
	}
}
