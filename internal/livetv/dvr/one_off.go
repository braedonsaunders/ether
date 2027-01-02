package dvr

import "time"

// oneOffAiring chooses the new airing for a single scheduled programme.
// Only channels with a managed plan can positively report a missing slot.
func oneOffAiring(guide map[string][]Programme, j Job, now time.Time, moves MovedGuide) (Programme, bool) {
	p, ok := movedAiring(guide, j, now, moves, nil)
	if ok {
		return p, true
	}
	if moves != nil && moves.PlanMoves(j.Programme.ChannelID) {
		p, ok = placeOf(guide, j)
		return p, ok && (!returns(j) || p.Start.After(now))
	}
	if returns(j) {
		return Programme{}, false
	}
	return nearbyAiring(guide[j.Programme.ChannelID], j, true)
}

// ReminderAiring uses the recording choice but never accepts title drift
// as proof of a move. The caller keeps an uncertain question on failure.
func ReminderAiring(original Programme, list []Programme, now time.Time, moves MovedGuide) (Programme, bool) {
	key := EpisodeKey(original)
	p, ok := oneOffAiring(map[string][]Programme{original.ChannelID: list}, Job{Programme: original, MatchKey: key, Status: JobScheduled}, now, moves)
	return p, ok && key == EpisodeKey(p) && !isAiringKey(key) && !(original.IsMovie() && original.GUID == "" && original.Year() == 0)
}
