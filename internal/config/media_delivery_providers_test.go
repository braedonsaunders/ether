package config

import (
	"maps"
	"testing"
)

// A saved choice for one service does not get past a locked server delivery,
// and is there again once the lock is gone.
func TestLockedMediaDeliveryHoldsForDebridServices(t *testing.T) {
	dir := t.TempDir()
	saved, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := saved.Update(func(c *Config) error {
		c.Server.MediaDeliveryProviders = map[string]string{DebridPremiumize: DeliveryRedirect}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ETHER_MEDIA_DELIVERY", DeliveryRelay)
	locked, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if locked.Get().Server.DirectMediaEnabled() || locked.EnvironmentLock("server.mediaDeliveryProviders") != "ETHER_MEDIA_DELIVERY" {
		t.Fatalf("providers = %v under a locked relay", locked.Get().Server.MediaDeliveryProviders)
	}
	// Saving something else keeps working, and keeps the saved choice.
	if err := locked.Update(func(c *Config) error { c.Server.FriendlyName = "Den"; return nil }); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ETHER_MEDIA_DELIVERY", "")
	open, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mode, chosen := open.Get().Server.MediaDeliveryFor(DebridPremiumize); !chosen || mode != DeliveryRedirect {
		t.Fatalf("saved choice = %q, %v", mode, chosen)
	}
}

func TestMediaDeliveryProvidersEnvironment(t *testing.T) {
	t.Setenv(MediaDeliveryProvidersEnv, " TorBox=redirect, premiumize=Redirect,alldebrid=relay,realdebrid=relay,nosuch=sideways,")
	locks, err := integrationEnvironmentLocks()
	if err != nil {
		t.Fatal(err)
	}
	lock, ok := locks["server.mediaDeliveryProviders"]
	want := map[string]string{"torbox": "redirect", "premiumize": "redirect", "alldebrid": "relay", "realdebrid": "relay"}
	if !ok || lock.environment != MediaDeliveryProvidersEnv || !maps.Equal(lock.value.(map[string]string), want) {
		t.Fatalf("lock = %+v, %v", lock.value, ok)
	}
	for _, bad := range []string{"premiumize=sideways", "premiumize", "torbox:redirect"} {
		t.Setenv(MediaDeliveryProvidersEnv, bad)
		if _, err := integrationEnvironmentLocks(); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
	t.Setenv(MediaDeliveryProvidersEnv, "nosuch=redirect")
	locks, err = integrationEnvironmentLocks()
	if _, locked := locks["server.mediaDeliveryProviders"]; err != nil || locked {
		t.Fatalf("unknown names alone: locked=%v err=%v", locked, err)
	}
}
