package subtitles

import "testing"

// Typeset sign shapes are ASS drawings: their text is path commands. As
// plain cues they showed as "m 0 0 l 100 0 ..." under the dialogue.
func TestParseASSDropsDrawings(t *testing.T) {
	script := `[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,{\i1}Hello{\i0}\Nthere
Dialogue: 1,0:00:01.00,0:00:03.00,Sign,,0,0,0,,{\an7\pos(10,10)\p1}m 0 0 l 100 0 100 100 0 100{\p0}
Dialogue: 0,0:00:04.00,0:00:05.00,Sign,,0,0,0,,{\pos(640,80)}TITAN
`
	cues, err := ParseASS(script)
	if err != nil {
		t.Fatal(err)
	}
	if len(cues) != 2 || cues[0].Text != "Hello\nthere" || cues[1].Text != "TITAN" {
		t.Fatalf("cues %q", cues)
	}
}
