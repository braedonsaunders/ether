package releaseparse

import "testing"

// Each kind of pair that TitlesMatch and EpisodeSeriesMatches decide, in both orders. A
// title that was compared before gives the same answers as a new one.
func TestTitlesReadOnce(t *testing.T) {
	const no, series, yes = 0, 1, 2 // series: only EpisodeSeriesMatches takes it
	pairs := []struct {
		a, b string
		want int
	}{
		{"", "", no}, {"", "Glass Harbour", no}, {"...", "Glass Harbour", no}, {"...", "???", no},
		{"Glass Harbour", "glass.harbour", yes}, {"The Glass Harbour", "Glass Harbour", yes}, {"Los Gatos", "Gatos", no}, {"Glass Harbour", "Glass Harbour 2", no}, {"Glass Harbour", "Harbour Glass", no},
		// Numerals and short forms.
		{"Glass Harbour II", "Glass Harbour 2", yes}, {"Seven", "7", yes}, {"Seven Harbours", "7 Harbours", no}, {"Harbour Seven", "Harbour 7", yes}, {"Eighty-Six", "86", yes}, {"Harbour V", "Harbour 5", yes}, {"V", "5", no},
		{"Moss Part One", "Moss Pt 1", yes}, {"Mister Moss", "Mr. Moss", no}, {"Dear Mister Moss", "Dear Mr. Moss", yes},
		// Words that are joined or not.
		{"Moss-Man", "MossMan", yes}, {"M.O.S.S.", "MOSS", yes}, {"M*O*S*S", "Moss", yes}, {"L.A. Harbour", "LA Harbour", yes}, {"U P", "Up", yes}, {"Copper & Moss", "Copper and Moss", yes}, {"Room One", "RoomOne", yes}, {"Room One", "Room1", no}, {"A 1", "A1", no}, {"AB 1", "AB1", yes},
		// A country.
		{"The Harbour (UK)", "The Harbour", yes}, {"Harbour US", "Harbour USA", no}, {"Harbour UK", "Harbour US", no}, {"US", "Harbour US", no}, {"Harbour II US", "Harbour 2", yes},
		// Two names in one.
		{"Glass Harbour AKA The Paper Moon", "Paper Moon", yes}, {"Glass.Harbour.A.K.A.Paper.Moon", "Glass Harbour", yes}, {"Glass Harbour AKA Paper Moon", "Paper Moon AKA Tin Rider", yes}, {"Glass Harbour AKA Paper Moon", "Tin Rider", no}, {"Glass Harbour A K A Paper Moon", "Glass Harbour", yes},
		{"Стеклянная гавань / Glass Harbour", "Glass Harbour", yes}, {"Стеклянная гавань / Glass Harbour", "Стеклянная гавань", yes}, {"Glass / Harbour", "Glass", no}, {"Glass / Harbour", "Glass Harbour", yes}, {"星の森 / Forest of Stars", "Forest of Stars", yes}, {"Стеклянная / гавань", "гавань", no}, {"나무 바다 / Tree Sea", "Tree Sea", yes}, {"ガラス / Glass", "Glass", yes}, {"の / Glass", "Glass", yes},
		// Other letters.
		{"Марс", "Mars", yes}, {"Ёлка", "Елка", yes}, {"Ёлка", "Yolka", yes}, {"Ёлка", "Elka", yes}, {"Ёлка", "Yelka", no}, {"Марс 2", "Mars II", yes}, {"Марс 2", "Mars", no}, {"Hafen für Glas", "Hafen fur Glas", yes}, {"Йолка", "Ёлка", yes}, {"ъ", "ь", no}, {"ъ", "Mars", no},
		{"나무 바다", "Namu Bada", yes}, {"나무 바다", "나무바다", yes}, {"나무 바다", "Namu", no}, {"ㄱ", "g", no}, {"나무 ㄱ", "Namu ㄱ", no}, {"한국어", "한구거", yes}, {"나무 Bada", "Namu 바다", yes},
		// What stands before or behind the name.
		{"Commander Moss or: How the Harbour Froze", "Commander Moss", yes}, {"Moss or (The Harbour)", "Moss", no}, {"Commander Moss or (The Harbour)", "Commander Moss", yes}, {"Commander Moss: The Harbour", "Commander Moss", no}, {"Commander Moss or: One", "Commander Moss or: Two", no},
		{"Tom Kestrel's Paper Harbour", "Paper Harbour", yes}, {"tom kestrel's Paper Harbour", "Paper Harbour", no}, {"The Kestrel's Paper Harbour", "Paper Harbour", no}, {"Tom Kestrel's Moss", "Moss", no}, {"Tom Kestrel’s Paper Harbour", "Ann Moss's Paper Harbour", yes},
		{"김나무의 푸른바다 여행", "푸른바다 여행", yes}, {"당신의 푸른바다 여행", "푸른바다 여행", no},
		// The initials of a subtitle.
		{"Copper & Moss: Old Harbour Patrol", "Copper and Moss OHP", series}, {"Copper & Moss: Old Harbour Patrol", "Copper & Moss: OHP", series}, {"Copper & Moss: Harbour Patrol", "Copper and Moss HP", no}, {"Copper & Moss: Old Harbour Patrol", "Copper and Moss", no},
		{"Copper: 2 Harbour Patrol", "Copper 2HP", no}, {"Copper: Альфа Бета Гамма", "Copper", no}, {"Марс: Old Harbour Patrol", "Mars OHP", series}, {"Tom Kestrel's Copper Moss: Old Harbour Patrol", "Copper Moss OHP", series},
	}
	for _, tc := range pairs {
		for _, way := range [][2]string{{tc.a, tc.b}, {tc.b, tc.a}} {
			a, b := way[0], way[1]
			if got := TitlesMatch(a, b); got != (tc.want == yes) {
				t.Errorf("TitlesMatch(%q, %q) = %t", a, b, got)
			}
			if got := EpisodeSeriesMatches(a, b); got != (tc.want != no) {
				t.Errorf("EpisodeSeriesMatches(%q, %q) = %t", a, b, got)
			}
			ra, rb := readTitle(a), readTitle(b)
			for range 2 {
				if ra.matches(rb) != (tc.want == yes) || ra.matchesSeries(rb) != (tc.want != no) {
					t.Errorf("%q and %q compared again", a, b)
				}
			}
		}
	}
	// One title compared with all others answers as a new one each time.
	for _, tc := range pairs {
		read := readTitle(tc.a)
		for _, other := range pairs {
			if read.matches(readTitle(other.b)) != TitlesMatch(tc.a, other.b) || read.matchesSeries(readTitle(other.b)) != EpisodeSeriesMatches(tc.a, other.b) {
				t.Errorf("%q after others: %q", tc.a, other.b)
			}
		}
	}
}
