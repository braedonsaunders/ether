package xtream

import (
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/xmltv"
)

func (i *instance) xmltv(w http.ResponseWriter, r *http.Request, l login) {
	xmltv.Serve(w, func(doc *xmltv.Writer) error {
		cs, err := i.host.LiveTV.Channels(r.Context(), l.viewer)
		if err != nil {
			return err
		}
		for _, c := range cs {
			doc.Channel(c.ID, c.Name)
		}
		now := i.liveNow()
		const batchSize = frontend.MaxLiveGuideExportChannels
		for start := 0; start < len(cs); start += batchSize {
			batch := cs[start:min(start+batchSize, len(cs))]
			ids := make([]string, len(batch))
			for j, c := range batch {
				ids[j] = c.ID
			}
			ps, err := i.host.LiveTV.Guide(r.Context(), l.viewer, frontend.LiveGuideQuery{
				Device: l.device, Channels: ids, From: now.Add(-6 * time.Hour), Until: now.Add(48 * time.Hour),
				Limit: 10000, PerChannelLimit: true,
			})
			if err != nil {
				return err
			}
			byChannel := make(map[string][]frontend.LiveProgramme, len(batch))
			for _, p := range ps {
				byChannel[p.ChannelID] = append(byChannel[p.ChannelID], p)
			}
			for _, channel := range batch {
				for _, p := range byChannel[channel.ID] {
					if p.End.After(p.Start) {
						doc.Programme(channel.ID, p.Start, p.End, p.Title, p.Summary, i.programmeIcon(r, l, p))
					}
				}
			}
		}
		return nil
	})
}
