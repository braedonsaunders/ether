"""Stands in for the data services PostersPlus asks, so its own pictures can be
compared with Ether's on the same art, logo and facts, without keys.

Reads titles.json and art/ next to it, answers TLS on 443 and writes every
request to requests.log. Runs in the container that up.sh starts.
"""
import datetime
import http.server
import json
import os
import re
import ssl
import urllib.parse

HERE = os.path.dirname(os.path.abspath(__file__))
TITLES = json.load(open(HERE + "/titles.json"))
LOG = open(HERE + "/requests.log", "a", buffering=1)


def find(ident):
    for t in TITLES:
        if str(t["tmdb"]) == str(ident) or t["imdb"] == ident:
            return t


def images(t):
    def im(path, w, h, lang):
        return {"file_path": path, "width": w, "height": h, "aspect_ratio": round(w / h, 3), "iso_639_1": lang,
                "iso_3166_1": None, "vote_average": 6.0, "vote_count": 20}
    out = {"id": t["tmdb"], "posters": [im("/%s-tall.png" % t["art"], 2000, 3000, None)],
           "backdrops": [im("/%s-wide.png" % t["art"], 3840, 2160, None)], "logos": []}
    if t.get("logo", True):
        out["logos"] = [im("/%s-logo.png" % t["art"], 800, 310, "en")]
    return out


def details(t):
    tv, year = t["type"] == "tv", t["year"]
    first = t.get("date", "%d-09-21" % year)
    keywords = [{"id": i, "name": k} for i, k in enumerate(t.get("keywords", []), 1)]
    d = {
        "id": t["tmdb"], "original_language": t.get("lang", "en"), "genres": t["genres"], "overview": "x", "popularity": 50,
        "vote_average": 8.0, "vote_count": 9000, "imdb_id": t["imdb"], "external_ids": {"imdb_id": t["imdb"], "tvdb_id": None},
        "poster_path": "/%s-tall.png" % t["art"], "backdrop_path": "/%s-wide.png" % t["art"],
        "production_companies": t.get("companies", []), "production_countries": [], "origin_country": ["US"],
        "spoken_languages": [], "status": t.get("status", "Ended" if tv else "Released"), "images": images(t),
        "credits": {"cast": t.get("cast", []), "crew": t.get("crew", [])},
        "aggregate_credits": {"cast": t.get("cast", []), "crew": t.get("crew", [])},
        "keywords": {"keywords": keywords, "results": keywords},
        "release_dates": {"results": [{"iso_3166_1": "US", "release_dates": [
            {"certification": t["cert"], "type": 3, "release_date": first + "T00:00:00.000Z"},
            {"certification": "", "type": 4, "release_date": first + "T00:00:00.000Z"}]}]},
        "content_ratings": {"results": [{"iso_3166_1": "US", "rating": t["cert"]}]},
    }
    if tv:
        last = t.get("last", "%d-05-13" % (year + 3))
        d.update(name=t["title"], original_name=t["title"], first_air_date=first, last_air_date=last, number_of_seasons=2,
                 number_of_episodes=24, networks=[], created_by=[], type="Scripted", in_production=False,
                 next_episode_to_air=None, last_episode_to_air=None, episode_run_time=[45],
                 seasons=[{"id": 1, "season_number": 1, "air_date": first, "episode_count": 12},
                          {"id": 2, "season_number": 2, "air_date": last, "episode_count": 12}])
    else:
        d.update(title=t["title"], original_title=t["title"], release_date=first, runtime=160, revenue=0, budget=0)
    return d


def tmdb(path, query):
    if m := re.match(r"/3/(movie|tv)/(\d+)(?:/(\w+))?$", path):
        t = find(m[2])
        if not t:
            return None
        d = details(t)
        return {"id": t["tmdb"], **d.get(m[3], {})} if m[3] else d
    if m := re.match(r"/3/find/(tt\d+)", path):
        t = find(m[1])
        return {k + "_results": [details(t)] if t and t["type"] == k else [] for k in ("movie", "tv")}
    if m := re.match(r"/3/trending/(movie|tv)/", path):
        page = int(query.get("page", ["1"])[0])
        rows = [{"id": 9000000 + i} for i in range(100)]
        for t in TITLES:
            if t["type"] == m[1] and t.get("trending"):
                rows[t["trending"] - 1] = {"id": t["tmdb"], "title": t["title"], "name": t["title"]}
        return {"page": page, "results": rows[(page - 1) * 20:page * 20], "total_pages": 5, "total_results": 100}
    return {"results": [], "page": 1, "total_pages": 1, "total_results": 0}


def mdblist(t):
    s = t.get("score")
    sources = ("letterboxd", "trakt", "tomatoes", "imdb", "tmdb")
    return {
        "title": t["title"], "year": t["year"], "type": "show" if t["type"] == "tv" else "movie",
        "ids": {"imdb": t["imdb"], "tmdb": t["tmdb"]}, "score": s or 0, "score_average": s or 0,
        "ratings": [{"source": x, "value": s, "score": s, "votes": 9000} for x in sources] if s else [],
        "keywords": [{"name": k} for k in t.get("mdbkeywords", [])], "genres": [], "certification": t["cert"],
        "age_rating": t.get("age", 14), "streams": [], "watch_providers": [], "response": True,
    }


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        host, url = self.headers.get("Host", ""), urllib.parse.urlsplit(self.path)
        query, body, kind = urllib.parse.parse_qs(url.query), None, "application/json"
        picture = re.search(r"/([\w-]+-(?:wide|tall|logo)\.png)$", url.path)
        if picture and os.path.exists(HERE + "/art/" + picture[1]):
            body, kind = open(HERE + "/art/" + picture[1], "rb").read(), "image/png"
        elif "themoviedb" in host:
            answer = tmdb(url.path, query)
            body = answer is not None and json.dumps(answer).encode()
        elif "mdblist" in host:
            m = re.search(r"/(tt\d+|\d+)/?$", url.path)
            t = find(m[1] if m else query.get("i", query.get("tm", [""]))[0])
            body = t and json.dumps(mdblist(t)).encode()
        code = 200 if body else 404
        LOG.write("%s %d %s %s\n" % (datetime.datetime.now().isoformat("T", "seconds"), code, host, url.path))
        body = body or b"{}"
        self.send_response(code)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    do_POST = do_GET


server = http.server.ThreadingHTTPServer(("", 443), Handler)
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain(HERE + "/tls/srv.pem", HERE + "/tls/srv.key")
server.socket = tls.wrap_socket(server.socket, server_side=True)
server.serve_forever()
