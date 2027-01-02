package transcode

import "github.com/braedonsaunders/ether/internal/store"

// These tables kept how fast a card and the processor took the HDR out, and which channels
// a card had been too slow for. The card does the work wherever it can now (card_rule.go),
// so nothing is measured or remembered, and nothing reads them.
func init() {
	store.Register("transcode", 3, `CREATE TABLE transcode_live_sdr (
 identity TEXT PRIMARY KEY, factor DOUBLE PRECISION NOT NULL, hardware_scale INTEGER NOT NULL);`)
	store.Register("transcode", 4, `
 ALTER TABLE transcode_live_sdr ADD COLUMN gpu_factor DOUBLE PRECISION NOT NULL DEFAULT 0;
 ALTER TABLE transcode_live_sdr ADD COLUMN gpu_method TEXT NOT NULL DEFAULT '';`)
	store.Register("transcode", 7, `CREATE TABLE transcode_live_sdr_hardware (
 build TEXT NOT NULL, device_scope TEXT NOT NULL,
 factor DOUBLE PRECISION NOT NULL, hardware_scale INTEGER NOT NULL,
 gpu_factor DOUBLE PRECISION NOT NULL, gpu_method TEXT NOT NULL,
 PRIMARY KEY (build, device_scope));`)
	store.Register("transcode", 5, `CREATE TABLE transcode_tone_speed (
 build TEXT NOT NULL, device_scope TEXT NOT NULL,
 source_range TEXT NOT NULL, encoder TEXT NOT NULL, ten_bit BOOLEAN NOT NULL, full_range BOOLEAN NOT NULL,
 input_height INTEGER NOT NULL, output_height INTEGER NOT NULL, fps DOUBLE PRECISION NOT NULL,
 gpu_method TEXT NOT NULL, cpu_factor DOUBLE PRECISION NOT NULL, gpu_factor DOUBLE PRECISION NOT NULL,
 software_decode BOOLEAN NOT NULL, hardware_scale BOOLEAN NOT NULL,
 PRIMARY KEY(build, device_scope, source_range, encoder, ten_bit, full_range, input_height, output_height, fps));`)
	store.Register("transcode", 8, `CREATE TABLE transcode_live_decode_speed (
 node TEXT NOT NULL, backend TEXT NOT NULL, device TEXT NOT NULL,
 identity TEXT NOT NULL, build TEXT NOT NULL, format TEXT NOT NULL, expires_at BIGINT NOT NULL,
 PRIMARY KEY(node, backend, device, identity, build, format));`)
}
