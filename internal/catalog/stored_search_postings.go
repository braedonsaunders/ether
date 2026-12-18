package catalog

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"modernc.org/sqlite"
)

const storedSearchPostingSchema = `
CREATE TABLE IF NOT EXISTS catalog_search_postings (
 gram TEXT NOT NULL,
 key BIGINT NOT NULL,
 tier INTEGER NOT NULL,
 kind TEXT NOT NULL,
 impact DOUBLE PRECISION NOT NULL,
 popularity DOUBLE PRECISION NOT NULL,
 PRIMARY KEY(gram,key)
);
CREATE TABLE IF NOT EXISTS catalog_search_frequency (
 gram TEXT PRIMARY KEY,
 documents BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS catalog_search_spellings (
 signature TEXT NOT NULL,
 word TEXT NOT NULL,
 PRIMARY KEY(signature,word)
);
`

const storedSearchPostingImpact = `
CREATE INDEX IF NOT EXISTS catalog_search_postings_impact
 ON catalog_search_postings(gram,tier,impact DESC,popularity DESC,key,kind);
`

const storedSearchPostingIndexes = `
CREATE INDEX IF NOT EXISTS catalog_search_postings_key ON catalog_search_postings(key,gram);
CREATE INDEX IF NOT EXISTS catalog_search_spellings_word ON catalog_search_spellings(word,signature);
`

type storedPosting struct {
	Gram string
	Tier int
}

const (
	postingExact = iota
	postingNear
	postingNameStart
	postingWordStart
	postingInfix
	postingCorrection
)

// Postings store the strongest lexical evidence for each document. The
// namespaces distinguish short prefixes, complete names, and interior grams.
func makeStoredPostings(words string) []storedPosting {
	terms := strings.Fields(words)
	if len(terms) == 0 {
		return nil
	}
	out := make([]storedPosting, 0, len(words)*3)
	add := func(namespace, text string, tier int) {
		out = append(out, storedPosting{namespace + text, tier})
	}
	prefixes := func(namespace, value string, tier int) {
		runes := []rune(value)
		for n := 1; n <= len(runes); n++ {
			add(namespace, string(runes[:n]), tier)
		}
	}
	joined := strings.Join(terms, "")
	add("n:", joined, postingExact)
	prefixes("h:", joined, postingNameStart)
	if len(terms) > 1 && isSearchArticle(terms[0]) {
		short := strings.Join(terms[1:], "")
		add("a:", short, postingNear)
		prefixes("h:", short, postingNameStart)
	}
	for _, word := range terms {
		prefixes("w:", word, postingWordStart)
		add("v:", word, postingCorrection)
		runes := []rune(word)
		for i := range runes {
			for n := 1; n <= 2 && i+n <= len(runes); n++ {
				if slices.ContainsFunc(runes[i:i+n], isUnspacedSearchRune) {
					add("u:", string(runes[i:i+n]), postingInfix)
				}
			}
		}
	}
	// Include the joined spelling for punctuation-free title queries.
	add("v:", joined, postingCorrection)
	runes := []rune(joined)
	for i := 0; i+3 <= len(runes); i++ {
		add("g:", string(runes[i:i+3]), postingInfix)
	}
	return out
}

// One- and two-deletion signatures locate plausible vocabulary entries.
// The query validates the edit distance once per spelling, before it reads
// any of the title postings for that spelling.
func spellingSignatures(word string, edits int) []string {
	runes := []rune(word)
	edits = min(edits, 2)
	if len(runes) < 7 {
		edits = min(edits, 1)
	}
	seen := map[string]struct{}{word: {}}
	for i := range runes {
		if edits == 0 {
			break
		}
		seen[string(runes[:i])+string(runes[i+1:])] = struct{}{}
		if edits == 1 {
			continue
		}
		for j := i + 1; j < len(runes); j++ {
			seen[string(runes[:i])+string(runes[i+1:j])+string(runes[j+1:])] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for signature := range seen {
		out = append(out, signature)
	}
	slices.Sort(out)
	return out
}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_lexeme_terms", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			words, _ := args[0].(string)
			terms := makeStoredPostings(words)
			if terms == nil {
				return "[]", nil
			}
			data, err := json.Marshal(terms)
			return string(data), err
		})
	sqlite.MustRegisterDeterministicScalarFunction("ether_lexeme_signatures", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			word, _ := args[0].(string)
			data, err := json.Marshal(spellingSignatures(word, 2))
			return string(data), err
		})
	sqlite.MustRegisterDeterministicScalarFunction("ether_search_impact", 2,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			popularity, _ := args[0].(float64)
			votes, _ := args[1].(int64)
			return popularityPrior(float64(float32(popularity)), int(votes)), nil
		})
	sqlite.MustRegisterDeterministicScalarFunction("ether_rank_distance", 3,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			a, _ := args[0].(string)
			b, _ := args[1].(string)
			edits, _ := args[2].(int64)
			var scratch []int
			return int64(editDistance([]rune(a), []rune(b), int(edits), &scratch)), nil
		})
}

// Replace one title's postings after its lexemes have been kept in sync.
// A franchise has its own namespace and is joined to its members on reads.
func rebuildStoredPostings(keys string, franchise, postgres bool) string {
	from := `CROSS JOIN json_each(ether_lexeme_terms(n.words)) AS term`
	gram, tier := `term.value->>'Gram'`, `CAST(term.value->>'Tier' AS INTEGER)`
	fields := "n.field<4"
	join := " JOIN catalog_titles t ON t.key=n.key"
	impact, popularity := "ether_search_impact(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count)", "t.popularity"
	scope := "substr(gram,1,2)<>'f:'"
	group := ",t.type,t.popularity,t.vote_count"
	kind, collation := "t.type", ""
	if postgres {
		from = "CROSS JOIN LATERAL ether_lexeme_terms(n.words) AS term"
		gram, tier = "(term.gram COLLATE \"C\")", "term.tier"
		collation = postgresLexemeCollation
		impact = "ether_search_impact(t.popularity,t.vote_count)"
	}
	if franchise {
		scope = "substr(gram,1,2)='f:'"
		fields = "n.field=5"
		join, impact, popularity, group, kind = "", "0.0", "0.0", "", "''"
		gram = "(('f:'||" + gram + ")" + collation + ")"
	}
	wordSource := "SELECT key,words FROM catalog_search_lexemes n WHERE n.key" + keys + " AND " + fields
	if !franchise {
		wordSource = "SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (" +
			"SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick " +
			"FROM catalog_search_lexemes n WHERE n.key" + keys + " AND " + fields +
			") named WHERE pick=1) distinct_names WHERE ordinal<=" + fmt.Sprint(searchMaxNames)
	} else {
		wordSource = "SELECT key,CASE WHEN substr(words,length(words)-10)` + collation + `=' collection' THEN substr(words,1,length(words)-11) ELSE words END AS words " +
			"FROM catalog_search_lexemes n WHERE n.key" + keys + " AND " + fields
	}
	projected := "SELECT " + gram + " AS gram,n.key,MIN(" + tier + ") AS tier," + kind + " AS kind," +
		impact + " AS impact," + popularity + " AS popularity FROM (" + wordSource + ") n" + join +
		" " + from + " GROUP BY " + gram + ",n.key" + group
	// Keep postings present before and after a rename. Their counters and
	// spelling signatures only change when a document joins or leaves a range.
	return "DELETE FROM catalog_search_postings WHERE key" + keys + " AND " + scope +
		" AND (key,gram" + collation + ") NOT IN (SELECT key,gram" + collation + " FROM (" + projected + ") next_postings);\n" +
		"INSERT INTO catalog_search_postings(gram,key,tier,kind,impact,popularity) " + projected +
		" ORDER BY gram,key ON CONFLICT(gram,key) DO UPDATE SET tier=excluded.tier,kind=excluded.kind," +
		"impact=excluded.impact,popularity=excluded.popularity WHERE " +
		"(catalog_search_postings.tier,catalog_search_postings.kind,catalog_search_postings.impact,catalog_search_postings.popularity)" +
		" IS DISTINCT FROM (excluded.tier,excluded.kind,excluded.impact,excluded.popularity);\n"
}

const sqliteStoredPostingTriggers = `
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_insert AFTER INSERT ON catalog_search_postings BEGIN
 INSERT INTO catalog_search_frequency(gram,documents) VALUES(NEW.gram,1)
 ON CONFLICT(gram) DO UPDATE SET documents=catalog_search_frequency.documents+1;
 INSERT INTO catalog_search_spellings(signature,word)
 SELECT value,substr(NEW.gram,3) FROM json_each(ether_lexeme_signatures(substr(NEW.gram,3)))
 WHERE substr(NEW.gram,1,2)='v:' AND length(NEW.gram) BETWEEN 5 AND 26
 AND (SELECT documents FROM catalog_search_frequency WHERE gram=NEW.gram)=1
 ON CONFLICT(signature,word) DO NOTHING;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_delete AFTER DELETE ON catalog_search_postings BEGIN
 UPDATE catalog_search_frequency SET documents=documents-1 WHERE gram=OLD.gram;
 DELETE FROM catalog_search_spellings WHERE word=substr(OLD.gram,3) AND substr(OLD.gram,1,2)='v:'
 AND (SELECT documents FROM catalog_search_frequency WHERE gram=OLD.gram)=0;
 DELETE FROM catalog_search_frequency WHERE gram=OLD.gram AND documents=0;
END;
`

func postgresStoredPostingFunctions() string {
	shortScripts := ""
	for _, class := range searchSubstringScripts {
		shortScripts += postgresLexemeAlphabet(class)
	}
	return `
CREATE OR REPLACE FUNCTION ether_search_impact(pop DOUBLE PRECISION,votes BIGINT)
RETURNS DOUBLE PRECISION LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT 0.02*least(1,log(1+greatest(0,pop::real::double precision))/2.5)
      + 0.08*least(1,log(1+greatest(0,votes::double precision))/4.6)
$$;
DO $$
BEGIN
 CREATE DOMAIN ether_search_gram AS TEXT COLLATE "C";
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_lexeme_terms(words TEXT) RETURNS TABLE(gram ether_search_gram,tier INTEGER)
LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE AS $$
 WITH parts AS (
  SELECT string_to_array(words COLLATE "C",' ') AS terms,replace(words COLLATE "C",' ','') AS joined
 ), names AS (
  SELECT joined,CASE WHEN terms[1] COLLATE "C" IN ('the','a','an') AND cardinality(terms)>1
   THEN array_to_string(terms[2:],'') COLLATE "C" ELSE '' COLLATE "C" END AS short,terms
  FROM parts WHERE joined COLLATE "C"<>''
 ), postings(gram,tier) AS (
 SELECT ('n:'||joined) COLLATE "C",0 FROM names
 UNION ALL SELECT ('a:'||short) COLLATE "C",1 FROM names WHERE short COLLATE "C"<>''
 UNION ALL SELECT ('h:'||left(s.name,len.n)) COLLATE "C",2 FROM names
  CROSS JOIN LATERAL (VALUES (joined),(short)) s(name)
  CROSS JOIN LATERAL generate_series(1,length(s.name)) len(n)
 UNION ALL SELECT ('w:'||left(w.word,len.n)) COLLATE "C",3 FROM names
  CROSS JOIN LATERAL unnest(terms) w(word) CROSS JOIN LATERAL generate_series(1,length(w.word)) len(n)
 UNION ALL SELECT ('g:'||substr(joined,pos.n,3)) COLLATE "C",4 FROM names
  CROSS JOIN LATERAL generate_series(1,length(joined)-2) pos(n)
 UNION ALL SELECT ('u:'||substr(w.word,pos.n,len.n)) COLLATE "C",4 FROM names
  CROSS JOIN LATERAL unnest(terms) w(word) CROSS JOIN LATERAL generate_series(1,length(w.word)) pos(n)
  CROSS JOIN LATERAL generate_series(1,least(2,length(w.word)-pos.n+1)) len(n)
  WHERE substr(w.word,pos.n,len.n) COLLATE "C" ~ '[` + shortScripts + `]'
 UNION ALL SELECT ('v:'||w.word) COLLATE "C",5 FROM names CROSS JOIN LATERAL unnest(terms || ARRAY[joined]) w(word)
 )
 SELECT CAST(postings.gram AS ether_search_gram) COLLATE "C",postings.tier FROM postings
$$;
CREATE OR REPLACE FUNCTION ether_lexeme_signatures(word TEXT) RETURNS SETOF TEXT
LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT word COLLATE "C"
 UNION SELECT (left(word,i-1)||substr(word,i+1)) COLLATE "C" FROM generate_series(1,length(word)) i
 UNION SELECT (left(word,i-1)||substr(word,i+1,j-i-1)||substr(word,j+1)) COLLATE "C"
  FROM generate_series(1,CASE WHEN length(word)>=7 THEN length(word) ELSE 0 END) i
  CROSS JOIN LATERAL generate_series(i+1,length(word)) j
$$;
CREATE OR REPLACE FUNCTION ether_sync_stored_posting_frequency() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE remaining BIGINT;
BEGIN
 IF TG_OP='INSERT' THEN
  INSERT INTO catalog_search_frequency(gram,documents) VALUES(NEW.gram,1)
  ON CONFLICT(gram) DO UPDATE SET documents=catalog_search_frequency.documents+1
  RETURNING documents INTO remaining;
  IF remaining=1 AND substr(NEW.gram,1,2) COLLATE "C"='v:' AND length(NEW.gram) BETWEEN 5 AND 26 THEN
   INSERT INTO catalog_search_spellings(signature,word)
   SELECT term,substr(NEW.gram,3) FROM ether_lexeme_signatures(substr(NEW.gram,3)) AS signatures(term)
   ON CONFLICT(signature,word) DO NOTHING;
  END IF;
 ELSE
  UPDATE catalog_search_frequency SET documents=documents-1 WHERE gram=OLD.gram COLLATE "C" RETURNING documents INTO remaining;
  IF remaining=0 THEN
   IF substr(OLD.gram,1,2) COLLATE "C"='v:' THEN DELETE FROM catalog_search_spellings WHERE word=substr(OLD.gram,3) COLLATE "C"; END IF;
   DELETE FROM catalog_search_frequency WHERE gram=OLD.gram COLLATE "C";
  END IF;
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_search_postings_frequency AFTER INSERT OR DELETE ON catalog_search_postings
 FOR EACH ROW EXECUTE FUNCTION ether_sync_stored_posting_frequency();
`
}
