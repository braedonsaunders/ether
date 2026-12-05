package profile

import (
	"time"

	tls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"

	"github.com/AIOStreams/impersonate/internal/hpackenc"
)

var dotNetCiphers = []uint16{
	tls.TLS_AES_256_GCM_SHA384, tls.TLS_CHACHA20_POLY1305_SHA256, tls.TLS_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384, tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
	0xc024, tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256,
	0xc028, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256,
}

// dotNet8 is false for Sonarr 4, which still runs .NET 6.
func servarr(name string, dotNet8 bool) *Profile {
	hello := openSSL{ciphers: dotNetCiphers, alpn: []string{"h2", "http/1.1"}, statusRequest: dotNet8}
	return &Profile{
		Name:           name,
		Hello:          hello.hello,
		ResumeSessions: true,
		IdleTimeout:    time.Minute,
		HTTP2: &HTTP2{
			Settings: []http2.Setting{
				{ID: http2.SettingEnablePush, Val: 0},
				{ID: http2.SettingInitialWindowSize, Val: 65535},
			},
			ConnectionWindow:      67043329,
			FirstStreamID:         1,
			PseudoHeaders:         []string{":method", ":scheme", ":authority", ":path"},
			HPACK:                 hpackenc.DotNet,
			WaitForSettings:       true,
			ProbeRTT:              true,
			ReturnWindowWithProbe: dotNet8,
			WindowUpdateRatio:     8,
			ScaleStreamWindow:     true,
		},
	}
}

func init() {
	register(
		servarr("prowlarr", true),
		servarr("radarr", true),
		servarr("sonarr", false),
		&Profile{
			// OkHttp 4.11 on JSSE.
			Name:          "nzbhydra2",
			Hello:         jsseHello,
			RecordVersion: tls.VersionTLS12,
			IdleTimeout:   5 * time.Minute,
			HTTP2: &HTTP2{
				Settings:         []http2.Setting{{ID: http2.SettingInitialWindowSize, Val: 16777216}},
				ConnectionWindow: 16711681,
				FirstStreamID:    3,
				PseudoHeaders:    []string{":method", ":path", ":authority", ":scheme"},
				HPACK:            hpackenc.OkHttp,
			},
		},
		&Profile{
			Name: "sabnzbd",
			Hello: openSSL{
				ciphers: []uint16{
					tls.TLS_AES_256_GCM_SHA384, tls.TLS_CHACHA20_POLY1305_SHA256, tls.TLS_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256, tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
					0xc024, 0xc028, tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256,
					0x009f, 0x009e, 0x006b, 0x0067,
				},
				alpn:              []string{"http/1.1"},
				postHandshakeAuth: true,
			}.hello,
			IdleTimeout: time.Minute,
		},
		&Profile{
			Name: "nzbget",
			Hello: openSSL{ciphers: []uint16{
				0x1302, 0x1303, 0x1301, 0xc02c, 0xc030, 0x009f, 0xcca9, 0xcca8, 0xccaa, 0xc02b,
				0xc02f, 0x009e, 0xc024, 0xc028, 0x006b, 0xc023, 0xc027, 0x0067, 0xc00a, 0xc014,
				0x0039, 0xc009, 0xc013, 0x0033, 0x009d, 0x009c, 0x003d, 0x003c, 0x0035, 0x002f,
			}}.hello,
			HTTP10:      true,
			IdleTimeout: time.Minute,
		},
		&Profile{
			Name:           "chrome",
			Hello:          chromeHello,
			ResumeSessions: true,
			IdleTimeout:    5 * time.Minute,
			HTTP2: &HTTP2{
				Settings: []http2.Setting{
					{ID: http2.SettingHeaderTableSize, Val: 65536},
					{ID: http2.SettingEnablePush, Val: 0},
					{ID: http2.SettingInitialWindowSize, Val: 6291456},
					{ID: http2.SettingMaxHeaderListSize, Val: 262144},
				},
				ConnectionWindow: 15663105,
				FirstStreamID:    1,
				PseudoHeaders:    []string{":method", ":authority", ":scheme", ":path"},
				// A navigation's.
				Priority:     &http2.PriorityParam{StreamDep: 0, Exclusive: true, Weight: 255},
				ExtraHeaders: [][2]string{{"priority", "u=0, i"}},
				HPACK:        hpackenc.Chromium,
			},
		},
	)
}
