package config

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
)

// HomeSettings names what a Home is made with, by content. A setting that no page of an app
// depends on is in neither, so saving it leaves every Home as it is.
//
// look only says how the titles are shown or which rows are chosen: a Home from before can be
// shown until there is a new one. limits is the rest, also what may take a title from
// somebody. On a Home from before, all of its titles are then asked for again first. A setting
// that is not named here is one of the limits.
func (c *Config) HomeSettings() (look, limits uint64) {
	if c == nil {
		return 0, 0
	}
	rest := *c
	rest.Server = Server{HomeNetworks: c.Server.HomeNetworks, AwayNetworks: c.Server.AwayNetworks}
	rest.FrontendPorts, rest.Cache, rest.SharedCache, rest.Database, rest.Outbound = nil, Cache{}, nil, Database{}, Outbound{}
	rest.Transcode, rest.DiscMenus, rest.Downloads, rest.Markers = Transcode{}, DiscMenus{}, Downloads{}, Markers{}
	rest.OpenSubtitles, rest.SubDL, rest.SubSource, rest.Napisy24, rest.NapiProjekt, rest.Subtitles = OpenSubtitles{}, SubDL{}, SubSource{}, Napisy24{}, NapiProjekt{}, Subtitles{}
	rest.Updates, rest.Telemetry, rest.Spike, rest.SignInProviders, rest.SetupComplete = Updates{}, Telemetry{}, Spike{}, nil, false
	rest.ClientIdentity, rest.Prowlarr = ClientIdentity{}, Prowlarr{}
	rest.Plex.FileCheckTimeout, rest.Plex.LatestCompatibilityVersion, rest.Plex.DisableWebhooks = 0, "", false
	rest.Plex.RemoteAccess, rest.Plex.UseUPnP, rest.Plex.PublicPort, rest.Plex.PublicHost = false, false, 0, ""
	rest.Plex.CertFile, rest.Plex.KeyFile, rest.Plex.CertHash, rest.Plex.SecureConnections = "", "", "", ""
	rest.LiveTV = LiveTV{OfferToApps: c.LiveTV.OfferToApps}

	seen := []any{Server{FriendlyName: c.Server.FriendlyName, MachineIdentifier: c.Server.MachineIdentifier, ResumeAfterSeconds: c.Server.ResumeAfterSeconds},
		LiveTV{LogoIndexURL: c.LiveTV.LogoIndexURL, LogoHosts: c.LiveTV.LogoHosts},
		rest.Posters, rest.Quality, rest.Resolver, rest.Usenet, rest.Indexers, rest.PluginIndexers, rest.IndexerSites, rest.Debrid,
		rest.Trakt, rest.Simkl, rest.MDBList, rest.MediUX, rest.LLM, rest.Extras, rest.Personalize, rest.RemuxDB}
	rest.Posters, rest.Quality, rest.Resolver, rest.Usenet, rest.Indexers, rest.PluginIndexers, rest.IndexerSites, rest.Debrid = Posters{}, Quality{}, Resolver{}, Usenet{}, nil, nil, IndexerSites{}, Debrid{}
	rest.Trakt, rest.Simkl, rest.MDBList, rest.MediUX, rest.LLM, rest.Extras, rest.Personalize, rest.RemuxDB = Trakt{}, Simkl{}, MDBList{}, MediUX{}, LLM{}, Extras{}, Personalize{}, RemuxDB{}
	return contentName(seen), contentName(rest)
}

func contentName(v any) uint64 {
	sum := sha256.New()
	if json.NewEncoder(sum).Encode(v) != nil {
		return 0
	}
	return max(1, binary.BigEndian.Uint64(sum.Sum(nil)))
}
