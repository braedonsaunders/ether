"""Asks the PostersPlus that up.sh started for one picture per design.

Runs in the fixture container: docker exec posters-look-fake python /rig/render.py [id ...]
Reads designs.json, writes out/<id>.webp and, with debug facts, out/<id>.json.
"""
import json
import os
import sys
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
titles = {t["key"]: t for t in json.load(open(HERE + "/titles.json"))}
os.makedirs(HERE + "/out", exist_ok=True)
for d in json.load(open(HERE + "/designs.json")):
    if sys.argv[1:] and d["id"] not in sys.argv[1:]:
        continue
    t = titles[d["title"]]
    url = "http://posters-look-ref:8000/poster?tmdb_id=%s&imdb_id=%s&type=%s&%s" % (
        t["tmdb"], t["imdb"], "series" if t["type"] == "tv" else "movie", d["query"])
    for suffix, name in (("", ".webp"), ("&debug=1", ".json")):
        try:
            with urllib.request.urlopen(url + suffix, timeout=90) as r:
                open(HERE + "/out/" + d["id"] + name, "wb").write(r.read())
        except Exception as e:
            print(d["id"], name, e)
print("done")
