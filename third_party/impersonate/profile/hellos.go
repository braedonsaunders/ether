package profile

import (
	"crypto/rand"
	"encoding/hex"

	tls "github.com/refraction-networking/utls"
)

// Sent as raw bytes; none of them changes the handshake.
const (
	extEncryptThenMAC    = 0x0016
	extPostHandshakeAuth = 0x0031
	extStatusRequestV2   = 0x0011
	extTrustAnchors      = 0xca34
	extChrome12e0        = 0x12e0
)

// Offered but never chosen over the elliptic curves.
const (
	ffdhe2048 tls.CurveID = 0x0100
	ffdhe3072 tls.CurveID = 0x0101
	ffdhe4096 tls.CurveID = 0x0102
	ffdhe6144 tls.CurveID = 0x0103
	ffdhe8192 tls.CurveID = 0x0104
)

const grease = tls.GREASE_PLACEHOLDER

// OpenSSL 3.5 writes its extensions in a fixed order; these switch on the
// optional ones.
type openSSL struct {
	ciphers           []uint16
	alpn              []string
	statusRequest     bool
	postHandshakeAuth bool
}

var openSSLSignatureAlgorithms = []tls.SignatureScheme{
	0x0905, 0x0906, 0x0904, // ML-DSA
	0x0403, 0x0503, 0x0603, 0x0807, 0x0808, 0x081a, 0x081b, 0x081c,
	0x0809, 0x080a, 0x080b, 0x0804, 0x0805, 0x0806,
	0x0401, 0x0501, 0x0601, 0x0303, 0x0301, 0x0302, 0x0402, 0x0502, 0x0602,
}

func (o openSSL) hello() *tls.ClientHelloSpec {
	exts := []tls.TLSExtension{
		&tls.RenegotiationInfoExtension{Renegotiation: tls.RenegotiateOnceAsClient},
		&tls.SNIExtension{},
		&tls.SupportedPointsExtension{SupportedPoints: []byte{0, 1, 2}},
		&tls.SupportedCurvesExtension{Curves: []tls.CurveID{
			tls.X25519MLKEM768, tls.X25519, tls.CurveP256, 0x001e, tls.CurveP384, tls.CurveP521, ffdhe2048, ffdhe3072,
		}},
		&tls.SessionTicketExtension{},
	}
	if o.statusRequest {
		exts = append(exts, &tls.StatusRequestExtension{})
	}
	if len(o.alpn) > 0 {
		exts = append(exts, &tls.ALPNExtension{AlpnProtocols: o.alpn})
	}
	exts = append(exts, &tls.GenericExtension{Id: extEncryptThenMAC}, &tls.ExtendedMasterSecretExtension{})
	if o.postHandshakeAuth {
		exts = append(exts, &tls.GenericExtension{Id: extPostHandshakeAuth})
	}
	exts = append(exts,
		&tls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: openSSLSignatureAlgorithms},
		&tls.SupportedVersionsExtension{Versions: []uint16{tls.VersionTLS13, tls.VersionTLS12}},
		&tls.PSKKeyExchangeModesExtension{Modes: []uint8{tls.PskModeDHE}},
		&tls.KeyShareExtension{KeyShares: []tls.KeyShare{{Group: tls.X25519MLKEM768}, {Group: tls.X25519}}},
		&tls.UtlsPreSharedKeyExtension{},
	)
	return &tls.ClientHelloSpec{CipherSuites: o.ciphers, CompressionMethods: []uint8{0}, Extensions: exts}
}

var jsseSignatureAlgorithms = []tls.SignatureScheme{
	0x0403, 0x0503, 0x0603, 0x0807, 0x0808, 0x0804, 0x0805, 0x0806,
	0x0809, 0x080a, 0x080b, 0x0401, 0x0501, 0x0601, 0x0402, 0x0303, 0x0301, 0x0302,
}

// SunJSSE as OkHttp 4 configures it.
func jsseHello() *tls.ClientHelloSpec {
	return &tls.ClientHelloSpec{
		CipherSuites: []uint16{
			tls.TLS_AES_256_GCM_SHA384, tls.TLS_AES_128_GCM_SHA256, tls.TLS_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384, tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
		},
		CompressionMethods: []uint8{0},
		Extensions: []tls.TLSExtension{
			&tls.SNIExtension{},
			&tls.StatusRequestExtension{},
			&tls.SupportedCurvesExtension{Curves: []tls.CurveID{
				tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521, 0x001e,
				ffdhe2048, ffdhe3072, ffdhe4096, ffdhe6144, ffdhe8192,
			}},
			&tls.SupportedPointsExtension{SupportedPoints: []byte{0}},
			&tls.ALPNExtension{AlpnProtocols: []string{"h2", "http/1.1"}},
			// One ocsp_multi request with no responder ids or extensions.
			&tls.GenericExtension{Id: extStatusRequestV2, Data: []byte{0x00, 0x07, 0x02, 0x00, 0x04, 0x00, 0x00, 0x00, 0x00}},
			&tls.ExtendedMasterSecretExtension{},
			&tls.SessionTicketExtension{},
			&tls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: jsseSignatureAlgorithms},
			&tls.SupportedVersionsExtension{Versions: []uint16{tls.VersionTLS13, tls.VersionTLS12}},
			&tls.PSKKeyExchangeModesExtension{Modes: []uint8{tls.PskModeDHE}},
			&tls.SignatureAlgorithmsCertExtension{SupportedSignatureAlgorithms: append(
				append([]tls.SignatureScheme{}, jsseSignatureAlgorithms...), 0x0203, 0x0201, 0x0202,
			)},
			&tls.KeyShareExtension{KeyShares: []tls.KeyShare{{Group: tls.X25519}, {Group: tls.CurveP256}}},
			&tls.RenegotiationInfoExtension{Renegotiation: tls.RenegotiateOnceAsClient},
		},
	}
}

// draft-ietf-tls-trust-anchor-ids, as Chrome sends it.
var chromeTrustAnchors = mustHex("00b80582df1302010582df1302060582df13020d0582df13020e0582df13020f0582df1302120582df1302130582df13021408839a648c9b2d010708839a648c9b2d010808839a648c9b2d010908839a648c9b2d010a08839a648c9b2d010b08839a648c9b2d010c08839a648c9b2d010d08839a648c9b2d011208839a648c9b2d011304d679090104d679090404d679090504d679090604d679090704d679090804d679090a04d679090b04d679090c04d679090d04d679090f")

// Chrome 157, which shuffles the extensions between the GREASE ones.
func chromeHello() *tls.ClientHelloSpec {
	return &tls.ClientHelloSpec{
		CipherSuites: []uint16{
			grease, tls.TLS_AES_128_GCM_SHA256, tls.TLS_AES_256_GCM_SHA384, tls.TLS_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256, tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA, tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
			tls.TLS_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_RSA_WITH_AES_128_CBC_SHA, tls.TLS_RSA_WITH_AES_256_CBC_SHA,
		},
		CompressionMethods: []uint8{0},
		Extensions: tls.ShuffleChromeTLSExtensions([]tls.TLSExtension{
			&tls.UtlsGREASEExtension{},
			&tls.SNIExtension{},
			&tls.GREASEEncryptedClientHelloExtension{
				CandidateCipherSuites: []tls.HPKESymmetricCipherSuite{{KdfId: 0x0001, AeadId: 0x0001}},
				CandidatePayloadLens:  []uint16{128, 160, 192, 224},
			},
			&tls.UtlsCompressCertExtension{Algorithms: []tls.CertCompressionAlgo{tls.CertCompressionBrotli}},
			&tls.PSKKeyExchangeModesExtension{Modes: []uint8{tls.PskModeDHE}},
			&tls.ApplicationSettingsExtensionNew{SupportedProtocols: []string{"h2"}},
			&tls.StatusRequestExtension{},
			&tls.SCTExtension{},
			&tls.SupportedCurvesExtension{Curves: []tls.CurveID{grease, tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384}},
			&tls.SupportedVersionsExtension{Versions: []uint16{grease, tls.VersionTLS13, tls.VersionTLS12}},
			&tls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []tls.SignatureScheme{
				tls.SignatureScheme(randomGREASE()), 0x0904, 0x0905, 0x0906,
				0x0403, 0x0804, 0x0401, 0x0503, 0x0805, 0x0501, 0x0806, 0x0601,
			}},
			&tls.SupportedPointsExtension{SupportedPoints: []byte{0}},
			&tls.GenericExtension{Id: extTrustAnchors, Data: chromeTrustAnchors},
			&tls.GenericExtension{Id: extChrome12e0, Data: []byte{0, 0}},
			&tls.KeyShareExtension{KeyShares: []tls.KeyShare{
				{Group: grease, Data: []byte{0}}, {Group: tls.X25519MLKEM768}, {Group: tls.X25519},
			}},
			&tls.RenegotiationInfoExtension{Renegotiation: tls.RenegotiateOnceAsClient},
			&tls.ALPNExtension{AlpnProtocols: []string{"h2", "http/1.1"}},
			&tls.SessionTicketExtension{},
			&tls.ExtendedMasterSecretExtension{},
			&tls.UtlsGREASEExtension{},
			&tls.UtlsPreSharedKeyExtension{},
		}),
	}
}

// uTLS leaves GREASE in signature algorithms to us.
func randomGREASE() uint16 {
	var b [1]byte
	_, _ = rand.Read(b[:])
	n := uint16(b[0] & 0x0f)
	return 0x0a0a | n<<12 | n<<4
}

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}
