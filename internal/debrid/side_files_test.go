package debrid

import "testing"

// What may be a video keeps a replaced copy on the account; what is content is
// restored. A picture is no video and is content, a program may hide a video
// and is no content.
func TestSideFiles(t *testing.T) {
	for _, tc := range []struct {
		files              []string
		mayBeVideo, wanted bool
	}{
		{[]string{"a.srt", "a.ass", "a.ssa", "a.idx", "a.sup", "a.vtt", "a.smi", "a.nfo", "a.txt", "a.sfv", "a.md5", "a.url", "Dir/A.TXT"}, false, false},
		{[]string{"a.jpg", "a.jpeg", "a.PNG", "a.sub", "Disc/Image.SUB"}, false, true},
		{[]string{"a.exe", "a.bat", "a.msi", "a.scr", "a.lnk", "a.jar", "jar/a.jar", "BDMV/a.exe", "BDMV/JAR/setup.exe", "JAR/Film/BDMV/tools/player.exe", "JAR/BDMV/a.jar", "BDMV/tools/JAR/a.jar"}, true, false},
		{[]string{"BDMV/JAR/00000/menu.txt"}, false, false},
		{[]string{"a.mkv", "a.iso", "a.flac", "a.epub", "a.cue", "a.gif", "a.rar", "a", "txt", "BDMV/index.bdmv"}, true, true},
		{[]string{"x.com.001", "x.com.002", "x.exe.0010", "x.com.part01.rar", "x.com.r00", "x.com.z01", "x.com.7z.001", "x.com.vol003+04.par2", "x.com/x.zip.001"}, true, true},
		{[]string{"x.com", "x.001.exe", "x.part01.exe"}, true, false},
		{[]string{"BDMV/JAR/00000.jar", "Film/BDMV/JAR/00000/a.jar", "/bdmv/jar/00000.JAR"}, true, true},
	} {
		for _, file := range tc.files {
			if got := !(ReplacedItem{}).covers([]KeepFile{{Path: file, Size: 1}}); got != tc.mayBeVideo {
				t.Errorf("%s may be a video: %t", file, got)
			}
			if got := !noContent(file); got != tc.wanted {
				t.Errorf("%s is content: %t", file, got)
			}
		}
	}
}
