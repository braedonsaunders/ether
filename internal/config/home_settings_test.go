package config

import (
	"reflect"
	"testing"
)

// Saving a setting that no Home depends on leaves the name of what Home is made with as it is.
// One that only says how or which titles are shown moves the look, any other the limits.
func TestHomeSettings(t *testing.T) {
	for name, tc := range map[string]struct {
		change       func(*Config)
		look, limits bool
	}{
		"nothing":            {func(*Config) {}, false, false},
		"the log":            {func(c *Config) { c.Server.LogLevel = "debug" }, false, false},
		"a paused film":      {func(c *Config) { c.Server.PausedStreamMinutes = 7 }, false, false},
		"the cache":          {func(c *Config) { c.Cache.PreloadSource = "recent" }, false, false},
		"the converter":      {func(c *Config) { c.Transcode.HWAccel = "none" }, false, false},
		"a certificate":      {func(c *Config) { c.Plex.CertHash = "new" }, false, false},
		"rewinding":          {func(c *Config) { n := 5; c.LiveTV.TimeshiftMinutes = &n }, false, false},
		"posters":            {func(c *Config) { c.Posters.Generation++ }, true, false},
		"a quality profile":  {func(c *Config) { c.Quality.Default = "other" }, true, false},
		"the assistant":      {func(c *Config) { c.LLM.Model = "other" }, true, false},
		"titles nobody has":  {func(c *Config) { c.Catalog.ShowUpcomingMovies = !c.Catalog.ShowUpcomingMovies }, false, true},
		"adult titles":       {func(c *Config) { c.Catalog.IncludeAdult = !c.Catalog.IncludeAdult }, false, true},
		"when a film counts": {func(c *Config) { c.Availability.Mode = ModeImmediate }, false, true},
		"Live TV in apps":    {func(c *Config) { off := false; c.LiveTV.OfferToApps = &off }, false, true},
		"an app":             {func(c *Config) { c.Frontends = map[string]Frontend{"plex": {Enabled: true}} }, false, true},
	} {
		before := Defaults(t.TempDir())
		after := clone(before)
		tc.change(&after)
		look, limits := before.HomeSettings()
		newLook, newLimits := after.HomeSettings()
		if look == 0 || limits == 0 || (look != newLook) != tc.look || (limits != newLimits) != tc.limits {
			t.Errorf("%s: the look moved %t, the limits %t", name, look != newLook, limits != newLimits)
		}
	}
}

// Of the settings of the server and of Live TV most mean nothing to Home, so a new one has to
// be named here: whether Home shows it, whether it can hide something, or neither.
func TestEverySettingOfTheServerIsNamedForHome(t *testing.T) {
	const nothing, seen, limit = "nothing", "seen", "limit"
	server := map[string]string{"MediaDelivery": nothing, "MediaDeliveryProviders": nothing, "NodeRoles": nothing, "InternalAddress": nothing, "StartupAnimation": nothing, "TrustedProxyCIDRs": nothing,
		"HomeNetworks": limit, "AwayNetworks": limit, "AllowRemoteConsole": nothing, "PortExplicit": nothing, "Port": nothing, "ConsolePort": nothing, "DisableConsoleOnMainPort": nothing,
		"PrivatePort": nothing, "BindAddress": nothing, "FriendlyName": seen, "ResumeAfterSeconds": seen, "PausedStreamMinutes": nothing, "MachineIdentifier": seen,
		"LogLevel": nothing, "DefaultStreamLimit": nothing, "MaxStreams": nothing, "ClusterWeight": nothing, "WebFrameOrigins": nothing, "Contact": nothing}
	live := map[string]string{"NodeID": nothing, "ServerNodes": nothing, "OfferToApps": limit, "TimeshiftMinutes": nothing, "LatencyProfile": nothing,
		"BreakScanDailyBytes": nothing, "BreakScanReleaseBytes": nothing, "BreakScanLargeReleaseBytes": nothing, "BreakScanAllowLarge": nothing,
		"LogoIndexURL": seen, "LogoHosts": seen, "Stability": nothing, "DVR": nothing}
	var fill func(reflect.Value)
	fill = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Bool:
			v.SetBool(!v.Bool())
		case reflect.Int, reflect.Int64:
			v.SetInt(v.Int() + 7)
		case reflect.String:
			v.SetString(v.String() + "x")
		case reflect.Slice:
			v.Set(reflect.MakeSlice(v.Type(), 1, 1))
			fill(v.Index(0))
		case reflect.Map:
			v.Set(reflect.MakeMap(v.Type()))
			key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			fill(key)
			fill(value)
			v.SetMapIndex(key, value)
		case reflect.Pointer:
			v.Set(reflect.New(v.Type().Elem()))
			fill(v.Elem())
		case reflect.Struct:
			for i := range v.NumField() {
				if v.Field(i).CanSet() {
					fill(v.Field(i))
				}
			}
		default:
			t.Fatalf("a setting of a kind this test doesn't know: %s", v.Type())
		}
	}
	for of, names := range map[string]map[string]string{"Server": server, "LiveTV": live} {
		all := reflect.TypeFor[Config]()
		field, _ := all.FieldByName(of)
		for i := range field.Type.NumField() {
			name := field.Type.Field(i).Name
			want, named := names[name]
			if !named {
				t.Errorf("%s.%s: does Home show it, can it hide something, or neither? Name it here and in HomeSettings", of, name)
				continue
			}
			before := Defaults(t.TempDir())
			after := clone(before)
			fill(reflect.ValueOf(&after).Elem().FieldByName(of).Field(i))
			look, limits := before.HomeSettings()
			newLook, newLimits := after.HomeSettings()
			got := nothing
			switch {
			case limits != newLimits:
				got = limit
			case look != newLook:
				got = seen
			}
			if got != want {
				t.Errorf("%s.%s counts as %q, want %q", of, name, got, want)
			}
		}
	}
}
