-- What beta 11 of 0.4.2 has for its search on PostgreSQL, from a database it made.
SET check_function_bodies=off;
DO $$ BEGIN CREATE DOMAIN ether_search_gram AS text COLLATE pg_catalog."C"; EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE OR REPLACE FUNCTION catalog_queue_commit(schema_name text) RETURNS void
    LANGUAGE plpgsql
    SET client_min_messages TO 'notice'
    AS $$
BEGIN
	IF current_setting('ether.catalog_commit_queued', true) IS DISTINCT FROM schema_name THEN
		INSERT INTO catalog_commit_pending VALUES (txid_current()) ON CONFLICT DO NOTHING;
		PERFORM set_config('ether.catalog_commit_queued', schema_name, true);
		PERFORM pg_notify('ether_cache_invalidation', schema_name || chr(10) || 'catalog-tallies');
		RAISE NOTICE USING ERRCODE = 'ET042', MESSAGE = 'Ether catalogue commit pending';
	END IF;
END $$;
CREATE OR REPLACE FUNCTION ether_lexeme_terms(words text, franchise boolean) RETURNS TABLE(gram ether_search_gram, tier integer)
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    SET jit TO 'off'
    AS $$
 WITH parts AS (
  SELECT string_to_array(words COLLATE "C",' ') AS terms,replace(words COLLATE "C",' ','') AS joined
 ), names AS (
  SELECT joined,CASE WHEN terms[1] COLLATE "C" IN ('the','a','an') AND cardinality(terms)>1
   THEN array_to_string(terms[2:],'') COLLATE "C" ELSE '' COLLATE "C" END AS short,terms
  FROM parts WHERE joined COLLATE "C"<>''
 ), postings(gram,tier) AS (
  SELECT ((CASE WHEN franchise THEN 'f:n:' ELSE 'n:' END)||joined) COLLATE "C",0 FROM names
  UNION ALL SELECT ((CASE WHEN franchise THEN 'f:n:' ELSE 'a:' END)||short) COLLATE "C",1 FROM names WHERE short COLLATE "C"<>''
  UNION ALL SELECT ((CASE WHEN franchise THEN 'f:h:' ELSE 'h:' END)||p.pref) COLLATE "C",2
   FROM names
   CROSS JOIN LATERAL (VALUES (joined),(short)) s(name)
   CROSS JOIN LATERAL generate_series(1,least(3,length(s.name))) len(n)
   CROSS JOIN LATERAL (SELECT left(s.name,len.n) COLLATE "C") p(pref)
   WHERE s.name COLLATE "C"<>''
  UNION ALL SELECT ('w:'||p.pref) COLLATE "C",
   CASE WHEN p.pref COLLATE "C"=joined COLLATE "C" THEN 0
        WHEN short COLLATE "C"<>'' AND p.pref COLLATE "C"=short COLLATE "C" THEN 1
        ELSE 2 END
   FROM names
   CROSS JOIN LATERAL (VALUES (joined),(short)) s(name)
   CROSS JOIN LATERAL generate_series(1,least(3,length(s.name))) len(n)
   CROSS JOIN LATERAL (SELECT left(s.name,len.n) COLLATE "C") p(pref)
   WHERE NOT franchise AND s.name COLLATE "C"<>''
  UNION ALL SELECT ('v:'||w.word) COLLATE "C",
   CASE WHEN w.word COLLATE "C"=joined COLLATE "C" THEN 0
        WHEN short COLLATE "C"<>'' AND w.word COLLATE "C"=short COLLATE "C" THEN 1
        WHEN starts_with(joined COLLATE "C",w.word COLLATE "C") OR (short COLLATE "C"<>'' AND starts_with(short COLLATE "C",w.word COLLATE "C")) THEN 2
        ELSE 3 END
   FROM names CROSS JOIN LATERAL unnest(terms) w(word)
   WHERE NOT franchise
  UNION ALL SELECT ('w:'||p.pref) COLLATE "C",
   CASE WHEN p.pref COLLATE "C"=joined COLLATE "C" THEN 0
        WHEN short COLLATE "C"<>'' AND p.pref COLLATE "C"=short COLLATE "C" THEN 1
        WHEN starts_with(joined COLLATE "C",p.pref COLLATE "C") OR (short COLLATE "C"<>'' AND starts_with(short COLLATE "C",p.pref COLLATE "C")) THEN 2
        ELSE 3 END
   FROM names CROSS JOIN LATERAL unnest(terms) w(word)
   CROSS JOIN LATERAL generate_series(1,least(3,length(w.word))) len(n)
   CROSS JOIN LATERAL (SELECT left(w.word,len.n) COLLATE "C") p(pref)
   WHERE NOT franchise
  UNION ALL SELECT ('u:'||substr(w.word,pos.n,len.n)) COLLATE "C",4 FROM names
   CROSS JOIN LATERAL unnest(terms) w(word) CROSS JOIN LATERAL generate_series(1,length(w.word)) pos(n)
   CROSS JOIN LATERAL generate_series(1,least(2,length(w.word)-pos.n+1)) len(n)
   WHERE NOT franchise AND substr(w.word,pos.n,len.n) COLLATE "C" ~ '[⺀-⺙⺛-⻳⼀-⿕々〇〡-〩〸-〻㐀-䶿一-鿿豈-舘並-龎𖿢-𖿣𖿰-𖿶𠀀-𪛟𪜀-𫠝𫠠-𬺭𬺰-𮯠𮯰-𮹝丽-𪘀𰀀-𱍊𱍐-𳑹ぁ-ゖゝ-ゟ𛀁-𛄟𛄲𛅐𛅑-𛅒🈀ァ-ヺヽ-ヿㇰ-ㇿ㋐-㋾㌀-㍗ｦ-ｯｱ-ﾝ𚿰-𚿳𚿵-𚿻𚿽-𚿾𛀀𛄠𛄡-𛄢𛅕𛅤𛅥-𛅧ᄀ-ᇿ〮-〯ㄱ-ㆎ㈀-㈞㉠-㉾ꥠ-ꥼ가-힣ힰ-ퟆퟋ-ퟻﾠ-ﾾￂ-ￇￊ-ￏￒ-ￗￚ-ￜก-ฺเ-๛]'
 )
 SELECT CAST(postings.gram AS ether_search_gram) COLLATE "C",MIN(postings.tier)
 FROM postings GROUP BY postings.gram
$$;
CREATE OR REPLACE FUNCTION ether_lexeme_words(name text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT
    AS $$
 SELECT btrim(regexp_replace(
   ether_search_lower(translate(normalize(name,NFD), '̴̵̶̷̸̡̢̧̨̛̖̗̘̙̜̝̞̟̠̣̤̥̦̩̪̫̬̭̮̯̰̱̲̳̹̺̻̼͇͈͉͍͎̀́̂̃̄̅̆̇̈̉̊̋̌̍̎̏̐̑̒̓̔̽̾̿̀́͂̓̈́͆͊͋͌̕̚ͅ͏ְֱֲֳִֵֶַָׇֹֺֻּֽֿׁׂًٌٍؘَؙُؚِّْٰܑ͓͔͕͖͙͚֑֖֛֢֣֤֥֦֧֪ׅٕٖٜٟۣ۪ۭܱܴܷܸܹܻܼܾ݂݄݆݈֚֭֮͐͑͒͗͛ͣͤͥͦͧͨͩͪͫͬͭͮͯ҃҄҅҆҇֒֓֔֕֗֘֙֜֝֞֟֠֡֨֩֫֬֯ׄؐؑؒؓؔؕؖؗٓٔٗ٘ٙٚٛٝٞۖۗۘۙۚۛۜ۟۠ۡۢۤۧۨ۫۬ܰܲܳܵܶܺܽܿ݀݁݃݅݇݉݊͘͜͟͢͝͞͠͡ަާިީުޫެޭޮޯްࣰࣱࣲ߲߽࡙࡚࡛࢙࢚࢛࣏࣐࣑࣒࣓ࣣࣦࣩ࣭࣮࣯ࣶࣹࣺ߫߬߭߮߯߰߱߳ࠖࠗ࠘࠙ࠛࠜࠝࠞࠟࠠࠡࠢࠣࠥࠦࠧࠩࠪࠫࠬ࠭ࢗ࢘࢜࢝࢞࢟࣊࣋࣌࣍࣎ࣔࣕࣖࣗࣘࣙࣚࣛࣜࣝࣞࣟ࣠࣡ࣤࣥࣧࣨ࣪࣫࣬ࣳࣴࣵࣷࣸࣻࣼࣽࣾࣿऀँंऺ़ुूृॄॅॆेै्॒॑॓॔ॕॖॗॢॣঁ়ুূৃৄ্ৢৣ৾ਁਂ਼ੁੂੇੈੋੌ੍ੑੰੱੵઁં઼ુૂૃૄૅેૈ્ૢૣૺૻૼ૽૾૿ଁ଼ିୁୂୃୄ୍୕ୖୢୣஂீ்ఀఄ఼ాిీెేైొోౌ్ౕౖౢౣಁ಼ಿೆೌ್ೢೣഀഁ഻഼ുൂൃൄ്ൢൣඁ්ිීුූัิีึืฺุู็่้๊๋์ํ๎ັິີຶື຺ຸູົຼ່້໊໋໌ໍ໎ཱཱཱིིུུ༹༘༙༵༷ྲྀཷླྀཹེཻོཽཾ྄ཱྀྀྂྃ྆྇ྍྎྏྐྑྒྒྷྔྕྖྗྙྚྛྜྜྷྞྟྠྡྡྷྣྤྥྦྦྷྨྩྪྫྫྷྭྮྯྰྱྲླྴྵྶྷྸྐྵྺྻྼ࿆ိီုူဲဳဴဵံ့္်ွှၘၙၞၟၠၱၲၳၴႂႅႆႍႝ፝፞፟ᜒᜓ᜔ᜲᜳᝒᝓᝲᝳ឴឵ិីឹឺុូួំ៉៊់៌៍៎៏័៑្៓៝᠋᠌᠍᠏ᢅᢆᢩᤠᤡᤢᤧᤨᤲ᤻ᨘ᤹᤺ᨗᨛᩖᩘᩙᩚᩛᩜᩝᩞ᩠ᩢᩥᩦᩧᩨᩩᩪᩫᩬᩳᩴ᩿᪵᪶᪷᪸᪹᪺᪽ᪿᫀ᫃᫄᫊᩵᩶᩷᩸᩹᩺᩻᩼᪰᪱᪲᪳᪴᪻᪼᫁᫂᫅᫆᫇᫈᫉᫋ᫌᫍᫎ᫏᫐᫑᫒᫓᫔᫕᫖᫗᫘᫙᫚᫛᫜᫝᫠᫡᫢᫣᫤᫥᫦᫧᫨᫩᫪᫫ᬀᬁᬂᬃ᬴ᬶᬷᬸᬹᬺᬼᭂ᭬᭫᭭᭮᭯᭰᭱᭲᭳ᮀᮁᮢᮣᮤᮥᮨᮩ᮫ᮬᮭ᯦ᯨᯩᯭᯯᯰᯱᰬᰭᰮᰯᰰᰱᰲᰳᰶ᳔᳢᳣᳤᳥᳦᳧᳨⃒⃓⃘⃙⃚⃥⃦⃪⃫᰷゙゚⵿᷐᷎᷺〪᳕᳖᳗᳘᳙᳜᳝᳞᳟᳭᷂᷊᷏᷹᷽᷿⃨⃬⃭⃮⃯〭᷷᷸〫᳐᳑᳒᳚᳛᳠᳴᳸᳹᷀᷁᷃᷄᷅᷆᷇᷈᷉᷋᷌᷑᷒ᷓᷔᷕᷖᷗᷘᷙᷚᷛᷜᷝᷞᷟᷠᷡᷢᷣᷤᷥᷦᷧᷨᷩᷪᷫᷬᷭᷮᷯᷰᷱᷲᷳᷴ᷵᷻᷾⃐⃑⃔⃕⃖⃗⃛⃜⃡⃧⃩⃰⳯⳰⳱ⷠⷡⷢⷣⷤⷥⷦⷧⷨⷩⷪⷫⷬⷭⷮⷯⷰⷱⷲⷳⷴⷵⷶⷷⷸⷹⷺⷻⷼⷽⷾⷿ꙯ꙴꙵꙶꙷꙸꙹꙺꙻ꙼꙽ꚞꚟ꛰꛱᷶〬᷼᷍ꠂ꠆ꠋꠥꠦ꠬꣄ꣅ꣠꣡꣢꣣꣤꣥꣦꣧꣨꣩꣪꣫꣬꣭꣮꣯꣰꣱ꣿꤦꤧꤨꤩꤪ꤫꤬꤭ꥇꥈꥉꥊꥋꥌꥍꥎꥏꥐꥑꦀꦁꦂ꦳ꦶꦷꦸꦹꦼꦽꧥꨩꨪꨫꨬꨭꨮꨱꨲꨵꨶꩃꩌꩼꪴꪰꪲꪳꪷꪸꪾ꪿꫁ꫬꫭ꫶ꯥꯨ꯭ﬞ︀︁︂︃︄︅︆︇︈︉︊︋︌︍︎️︧︨︩︪︫︬︭𐇽𐋠︠︡︢︣︤︥︦︮︯𐍶𐍷𐍸𐍹𐍺𐨁𐨂𐨃𐨅𐨆𐨌𐨍𐨎𐨹𐨿𐨺𐫦𐨏𐨸𐫥𐴤𐴥𐴦𐴧𐵩𐵪𐵫𐵬𐵭𐺫𐺬𐻺𐻻𐻼𐻽𐻾𐻿𐽆𐽇𐽋𐽍𐽎𐽏𐽐𐾃𐾅𐽈𐽉𐽊𐽌𐾂𐾄𑀁𑀸𑀹𑀺𑀻𑀼𑀽𑀾𑀿𑁀𑁁𑁂𑁃𑁄𑁅𑁆𑁰𑁳𑁴𑁿𑂀𑂁𑂳𑂴𑂵𑂶𑂺𑂹𑃂𑄀𑄁𑄂𑄧𑄨𑄩𑄪𑄫𑄭𑄮𑄯𑄰𑄱𑄲𑅳𑄳𑄴𑆀𑆁𑆶𑆷𑆸𑆹𑆺𑆻𑆼𑆽𑆾𑇉𑇊𑇋𑇌𑇏𑈯𑈰𑈱𑈴𑈶𑈷𑈾𑉁𑋟𑋣𑋤𑋥𑋦𑋧𑋨𑋩𑋪𑌀𑌁𑌻𑌼𑍀𑍦𑍧𑍨𑍩𑍪𑍫𑍬𑍰𑍱𑍲𑍳𑍴𑎻𑎼𑎽𑎾𑎿𑏀𑏎𑏐𑏒𑏡𑏢𑐸𑐹𑐺𑐻𑐼𑐽𑐾𑐿𑑂𑑃𑑄𑑆𑑞𑒳𑒴𑒵𑒶𑒷𑒸𑒺𑒿𑓀𑓃𑓂𑖲𑖳𑖴𑖵𑖼𑖽𑗀𑖿𑗜𑗝𑘳𑘴𑘵𑘶𑘷𑘸𑘹𑘺𑘽𑘿𑙀𑚫𑚭𑚰𑚱𑚲𑚳𑚴𑚵𑚷𑜝𑜟𑜢𑜣𑜤𑜥𑜧𑜨𑜩𑜪𑜫𑠯𑠰𑠱𑠲𑠳𑠴𑠵𑠶𑠷𑠺𑠹𑤻𑤼𑥃𑤾𑧔𑧕𑧖𑧗𑧚𑧛𑧠𑨁𑨂𑨃𑨄𑨅𑨆𑨇𑨈𑨉𑨊𑨳𑨴𑨵𑨶𑨷𑨸𑨻𑨼𑨽𑨾𑩇𑩑𑩒𑩓𑩔𑩕𑩖𑩙𑩚𑩛𑪊𑪋𑪌𑪍𑪎𑪏𑪐𑪑𑪒𑪓𑪔𑪕𑪖𑪘𑪙𑭠𑭢𑭣𑭤𑭦𑰰𑰱𑰲𑰳𑰴𑰵𑰶𑰸𑰹𑰺𑰻𑰼𑰽𑰿𑲒𑲓𑲔𑲕𑲖𑲗𑲘𑲙𑲚𑲛𑲜𑲝𑲞𑲟𑲠𑲡𑲢𑲣𑲤𑲥𑲦𑲧𑲪𑲫𑲬𑲭𑲮𑲯𑲰𑲲𑲳𑲵𑲶𑴱𑴲𑴳𑴴𑴵𑴶𑴺𑴼𑴽𑴿𑵀𑵁𑵂𑵃𑵄𑵅𑵇𑶐𑶑𑶕𑶗𑻳𑻴𑼀𑼁𑼶𑼷𑼸𑼹𑼺𑽀𑽂𑽚𓑀𓑇𓑈𓑉𓑊𓑋𓑌𓑍𓑎𓑏𓑐𓑑𓑒𓑓𓑔𓑕𖄣𖄠𖄡𖄢𖄣𖄤𖄥𖄦𖄧𖄨𖄩𖄭𖄮𖫰𖫱𖫲𖫳𖫴𖄯𖬰𖬱𖬲𖬳𖬴𖬵𖬶𖽏𖾏𖾐𖾑𖾒𖿤𛲝𛲞𜼀𜼁𜼂𜼃𜼄𜼅𜼆𜼇𜼈𜼉𜼊𜼋𜼌𜼍𜼎𜼏𜼐𜼑𜼒𜼓𜼔𜼕𜼖𜼗𜼘𜼙𜼚𜼛𜼜𜼝𜼞𜼟𜼠𜼡𜼢𜼣𜼤𜼥𜼦𜼧𜼨𜼩𜼪𜼫𜼬𜼭𜼰𜼱𜼲𜼳𜼴𜼵𜼶𜼷𜼸𜼹𜼺𜼻𜼼𜼽𜼾𜼿𜽀𜽁𜽂𜽃𜽄𜽅𜽆𝅧𝅨𝅩𝅻𝅼𝅽𝅾𝅿𝆀𝆁𝆂𝆊𝆋𝆅𝆆𝆇𝆈𝆉𝆪𝆫𝆬𝆭𝉂𝉃𝉄𝨀𝨁𝨂𝨃𝨄𝨅𝨆𝨇𝨈𝨉𝨊𝨋𝨌𝨍𝨎𝨏𝨐𝨑𝨒𝨓𝨔𝨕𝨖𝨗𝨘𝨙𝨚𝨛𝨜𝨝𝨞𝨟𝨠𝨡𝨢𝨣𝨤𝨥𝨦𝨧𝨨𝨩𝨪𝨫𝨬𝨭𝨮𝨯𝨰𝨱𝨲𝨳𝨴𝨵𝨶𝨻𝨼𝨽𝨾𝨿𝩀𝩁𝩂𝩃𝩄𝩅𝩆𝩇𝩈𝩉𝩊𝩋𝩌𝩍𝩎𝩏𝩐𝩑𝩒𝩓𝩔𝩕𝩖𝩗𝩘𝩙𝩚𝩛𝩜𝩝𝩞𝩟𝩠𝩡𝩢𝩣𝩤𝩥𝩦𝩧𝩨𝩩𝩪𝩫𝩬𝩵𝪄𝪛𝪜𝪝𝪞𝪟𝪡𝪢𝪣𝪤𝪥𝪦𝪧𝪨𝪩𝪪𝪫𝪬𝪭𝪮𝪯𞓮𞗯𞀀𞀁𞀂𞀃𞀄𞀅𞀆𞀈𞀉𞀊𞀋𞀌𞀍𞀎𞀏𞀐𞀑𞀒𞀓𞀔𞀕𞀖𞀗𞀘𞀛𞀜𞀝𞀞𞀟𞀠𞀡𞀣𞀤𞀦𞀧𞀨𞀩𞀪𞂏𞄰𞄱𞄲𞄳𞄴𞄵𞄶𞊮𞋬𞋭𞋮𞋯𞓯𞗮𞓬𞓭𞛣𞛦𞛮𞛯𞛵𞥊𞣐𞣑𞣒𞣓𞣔𞣕𞣖𞥄𞥅𞥆𞥇𞥈𞥉󠄀󠄁󠄂󠄃󠄄󠄅󠄆󠄇󠄈󠄉󠄊󠄋󠄌󠄍󠄎󠄏󠄐󠄑󠄒󠄓󠄔󠄕󠄖󠄗󠄘󠄙󠄚󠄛󠄜󠄝󠄞󠄟󠄠󠄡󠄢󠄣󠄤󠄥󠄦󠄧󠄨󠄩󠄪󠄫󠄬󠄭󠄮󠄯󠄰󠄱󠄲󠄳󠄴󠄵󠄶󠄷󠄸󠄹󠄺󠄻󠄼󠄽󠄾󠄿󠅀󠅁󠅂󠅃󠅄󠅅󠅆󠅇󠅈󠅉󠅊󠅋󠅌󠅍󠅎󠅏󠅐󠅑󠅒󠅓󠅔󠅕󠅖󠅗󠅘󠅙󠅚󠅛󠅜󠅝󠅞󠅟󠅠󠅡󠅢󠅣󠅤󠅥󠅦󠅧󠅨󠅩󠅪󠅫󠅬󠅭󠅮󠅯󠅰󠅱󠅲󠅳󠅴󠅵󠅶󠅷󠅸󠅹󠅺󠅻󠅼󠅽󠅾󠅿󠆀󠆁󠆂󠆃󠆄󠆅󠆆󠆇󠆈󠆉󠆊󠆋󠆌󠆍󠆎󠆏󠆐󠆑󠆒󠆓󠆔󠆕󠆖󠆗󠆘󠆙󠆚󠆛󠆜󠆝󠆞󠆟󠆠󠆡󠆢󠆣󠆤󠆥󠆦󠆧󠆨󠆩󠆪󠆫󠆬󠆭󠆮󠆯󠆰󠆱󠆲󠆳󠆴󠆵󠆶󠆷󠆸󠆹󠆺󠆻󠆼󠆽󠆾󠆿󠇀󠇁󠇂󠇃󠇄󠇅󠇆󠇇󠇈󠇉󠇊󠇋󠇌󠇍󠇎󠇏󠇐󠇑󠇒󠇓󠇔󠇕󠇖󠇗󠇘󠇙󠇚󠇛󠇜󠇝󠇞󠇟󠇠󠇡󠇢󠇣󠇤󠇥󠇦󠇧󠇨󠇩󠇪󠇫󠇬󠇭󠇮󠇯-''’‘.‐‑','')) COLLATE "C",
   '[^A-Za-zªµºÀÁ-ÖØ-öø-ˁˆ-ˑˠ-ˤˬˮͰ-ʹͶ-ͷͺ-ͽͿΆΈ-ΊΌΎΏ-ΡΣ-ϵϷ-ҁҊ-ԯԱ-Ֆՙՠա-ֈא-תׯ-ײؠ-يٮ-ٯٱ-ۓەۥۦۮۯۺۻ-ۼۿܐܒ-ܯݍ-ޥޱߊߋ-ߪߴ-ߵߺࠀࠁ-ࠕࠚࠤࠨࡀࡁ-ࡘࡠ-ࡪࡰ-ࢇࢉ-࢏ࢠ-ࣉऄ-हऽॐक़-ॡॱ-ঀঅ-ঌএ-ঐও-নপ-রলশষ-হঽৎড়-ঢ়য়-ৡৰ-ৱৼਅਆ-ਊਏ-ਐਓ-ਨਪ-ਰਲ-ਲ਼ਵ-ਸ਼ਸ-ਹਖ਼-ੜਫ਼ੲੳ-ੴઅ-ઍએ-ઑઓ-નપ-રલ-ળવ-હઽૐૠ-ૡૹଅଆ-ଌଏ-ଐଓ-ନପ-ରଲ-ଳଵ-ହଽଡ଼ଢ଼ୟୠ-ୡୱஃஅ-ஊஎ-ஐஒ-கங-சஜஞடணதநன-பம-ஹௐఅఆ-ఌఎ-ఐఒ-నప-హఽౘౙ-ౚ౜-ౝౠ-ౡಀಅಆ-ಌಎ-ಐಒ-ನಪ-ಳವ-ಹಽ೜ೝ-ೞೠ-ೡೱ-ೲഄ-ഌഎ-ഐഒ-ഺഽൎൔ-ൖൟ-ൡൺ-ൿඅ-ඖක-නඳ-රලවශ-ෆก-ะา-ำเ-ๆກ-ຂຄຆງ-ຊຌ-ຣລວຨ-ະາ-ຳຽເແ-ໄໆໜໝ-ໟༀཀཁ-ཇཉ-ཬྈ-ྌက-ဪဿၐၑ-ၕၚ-ၝၡၥၦၮၯ-ၰၵ-ႁႎႠႡ-ჅჇჍა-ჺჼ-ቈቊ-ቍቐ-ቖቘቚቛ-ቝበ-ኈኊ-ኍነ-ኰኲ-ኵኸ-ኾዀዂዃ-ዅወ-ዖዘ-ጐጒ-ጕጘ-ፚᎀ-ᎏᎠ-Ᏽᏸ-ᏽᐁ-ᙬᙯ-ᙿᚁ-ᚚᚠ-ᛪᛱ-ᛸᜀ-ᜑᜟ-ᜱᝀ-ᝑᝠ-ᝬᝮ-ᝰក-ឳៗៜᠠ-ᡸᢀ-ᢄᢇ-ᢨᢪᢰᢱ-ᣵᤀ-ᤞᥐ-ᥭᥰ-ᥴᦀ-ᦫᦰ-ᧉᨀ-ᨖᨠ-ᩔᪧᬅᬆ-ᬳᭅ-ᭌᮃ-ᮠᮮ-ᮯᮺ-ᯥᰀ-ᰣᱍ-ᱏᱚ-ᱽᲀ-ᲊᲐ-ᲺᲽ-Ჿᳩ-ᳬᳮ-ᳳᳵ-ᳶᳺᴀᴁ-ᶿḀ-ἕἘ-Ἕἠ-ὅὈ-Ὅὐ-ὗὙὛὝὟὠ-ώᾀ-ᾴᾶ-ᾼιῂῃ-ῄῆ-ῌῐ-ΐῖ-Ίῠ-Ῥῲ-ῴῶ-ῼⁱⁿₐ-ₜℂℇℊ-ℓℕℙℚ-ℝℤΩℨKÅ-ℭℯ-ℹℼ-ℿⅅ-ⅉⅎↃↄⰀⰁ-ⳤⳫ-ⳮⳲ-ⳳⴀ-ⴥⴧⴭⴰ-ⵧⵯⶀⶁ-ⶖⶠ-ⶦⶨ-ⶮⶰ-ⶶⶸ-ⶾⷀ-ⷆⷈ-ⷎⷐ-ⷖⷘ-ⷞⸯ々〆〱〲-〵〻-〼ぁ-ゖゝ-ゟァ-ヺー-ヿㄅ-ㄯㄱ-ㆎㆠ-ㆿㇰ-ㇿ㐀-䶿一-ꒌꓐ-ꓽꔀ-ꘌꘐ-ꘟꘪ-ꘫꙀ-ꙮꙿ-ꚝꚠ-ꛥꜗ-ꜟꜢ-ꞈꞋ-Ƛ꟱-ꠁꠃ-ꠅꠇ-ꠊꠌ-ꠢꡀ-ꡳꢂ-ꢳꣲ-ꣷꣻꣽꣾꤊꤋ-ꤥꤰ-ꥆꥠ-ꥼꦄ-ꦲꧏꧠꧡ-ꧤꧦ-ꧯꧺ-ꧾꨀ-ꨨꩀ-ꩂꩄ-ꩋꩠ-ꩶꩺꩾꩿ-ꪯꪱꪵꪶꪹꪺ-ꪽꫀꫂꫛ-ꫝꫠ-ꫪꫲ-ꫴꬁ-ꬆꬉ-ꬎꬑ-ꬖꬠ-ꬦꬨ-ꬮꬰ-ꭚꭜ-ꭩꭰ-ꯢ가-힣ힰ-ퟆퟋ-ퟻ豈-舘並-龎ﬀ-ﬆﬓ-ﬗיִײַﬠ-ﬨשׁ-זּטּ-לּמּנּסּףּפּצּקּ-ﮱﯓ-ﴽﵐ-ﶏﶒ-ﷇﷰ-ﷻﹰ-ﹴﹶ-ﻼＡ-Ｚａ-ｚｦ-ﾾￂ-ￇￊ-ￏￒ-ￗￚ-ￜ𐀀-𐀋𐀍-𐀦𐀨-𐀺𐀼-𐀽𐀿-𐁍𐁐-𐁝𐂀-𐃺𐊀-𐊜𐊠-𐋐𐌀-𐌟𐌭-𐍀𐍂-𐍉𐍐-𐍵𐎀-𐎝𐎠-𐏃𐏈-𐏏𐐀-𐒝𐒰-𐓓𐓘-𐓻𐔀-𐔧𐔰-𐕣𐕰-𐕺𐕼-𐖊𐖌-𐖒𐖔-𐖕𐖗-𐖡𐖣-𐖱𐖳-𐖹𐖻-𐖼𐗀-𐗳𐘀-𐜶𐝀-𐝕𐝠-𐝧𐞀-𐞅𐞇-𐞰𐞲-𐞺𐠀-𐠅𐠈𐠊𐠋-𐠵𐠷-𐠸𐠼𐠿𐡀-𐡕𐡠-𐡶𐢀-𐢞𐣠-𐣲𐣴-𐣵𐤀-𐤕𐤠-𐤹𐥀-𐥙𐦀-𐦷𐦾-𐦿𐨀𐨐𐨑-𐨓𐨕-𐨗𐨙-𐨵𐩠-𐩼𐪀-𐪜𐫀-𐫇𐫉-𐫤𐬀-𐬵𐭀-𐭕𐭠-𐭲𐮀-𐮑𐰀-𐱈𐲀-𐲲𐳀-𐳲𐴀-𐴣𐵊-𐵥𐵯-𐶅𐺀-𐺩𐺰-𐺱𐻂-𐻇𐼀-𐼜𐼧𐼰𐼱-𐽅𐽰-𐾁𐾰-𐿄𐿠-𐿶𑀃-𑀷𑁱-𑁲𑁵𑂃𑂄-𑂯𑃐-𑃨𑄃-𑄦𑅄𑅇𑅐-𑅲𑅶𑆃𑆄-𑆲𑇁-𑇄𑇚𑇜𑈀-𑈑𑈓-𑈫𑈿-𑉀𑊀-𑊆𑊈𑊊𑊋-𑊍𑊏-𑊝𑊟-𑊨𑊰-𑋞𑌅-𑌌𑌏-𑌐𑌓-𑌨𑌪-𑌰𑌲-𑌳𑌵-𑌹𑌽𑍐𑍝-𑍡𑎀-𑎉𑎋𑎎𑎐-𑎵𑎷𑏑𑏓𑐀𑐁-𑐴𑑇-𑑊𑑟-𑑡𑒀-𑒯𑓄-𑓅𑓇𑖀𑖁-𑖮𑗘-𑗛𑘀-𑘯𑙄𑚀𑚁-𑚪𑚸𑜀𑜁-𑜚𑝀-𑝆𑠀-𑠫𑢠-𑣟𑣿-𑤆𑤉𑤌𑤍-𑤓𑤕-𑤖𑤘-𑤯𑤿𑥁𑦠-𑦧𑦪-𑧐𑧡𑧣𑨀𑨋𑨌-𑨲𑨺𑩐𑩜-𑪉𑪝𑪰𑪱-𑫸𑯀-𑯠𑰀-𑰈𑰊-𑰮𑱀𑱲𑱳-𑲏𑴀-𑴆𑴈-𑴉𑴋-𑴰𑵆𑵠𑵡-𑵥𑵧-𑵨𑵪-𑶉𑶘𑶰𑶱-𑷛𑻠-𑻲𑼂𑼄𑼅-𑼐𑼒-𑼳𑾰𒀀𒀁-𒎙𒒀-𒕃𒾐-𒿰𓀀-𓐯𓑁-𓑆𓑠-𔏺𔐀-𔙆𖄀-𖄝𖠀-𖨸𖩀-𖩞𖩰-𖪾𖫐-𖫭𖬀-𖬯𖭀-𖭃𖭣-𖭷𖭽-𖮏𖵀-𖵬𖹀-𖹿𖺠-𖺸𖺻-𖻓𖼀-𖽊𖽐𖾓𖾔-𖾟𖿠-𖿡𖿣𖿲𖿳𗀀𗀁-𘳕𘳿-𘴞𘶀-𘷲𚿰-𚿳𚿵-𚿻𚿽-𚿾𛀀-𛄢𛄲𛅐𛅑-𛅒𛅕𛅤𛅥-𛅧𛅰-𛋻𛰀-𛱪𛱰-𛱼𛲀-𛲈𛲐-𛲙𝐀-𝑔𝑖-𝒜𝒞-𝒟𝒢𝒥𝒦𝒩𝒪-𝒬𝒮-𝒹𝒻𝒽𝒾-𝓃𝓅-𝔅𝔇-𝔊𝔍-𝔔𝔖-𝔜𝔞-𝔹𝔻-𝔾𝕀-𝕄𝕆𝕊𝕋-𝕐𝕒-𝚥𝚨-𝛀𝛂-𝛚𝛜-𝛺𝛼-𝜔𝜖-𝜴𝜶-𝝎𝝐-𝝮𝝰-𝞈𝞊-𝞨𝞪-𝟂𝟄-𝟋𝼀-𝼞𝼥-𝼪𞀰-𞁭𞄀-𞄬𞄷-𞄽𞅎𞊐𞊑-𞊭𞋀-𞋫𞓐-𞓫𞗐-𞗭𞗰𞛀𞛁-𞛞𞛠-𞛢𞛤-𞛥𞛧-𞛭𞛰-𞛴𞛾-𞛿𞟠-𞟦𞟨-𞟫𞟭-𞟮𞟰-𞟾𞠀-𞣄𞤀-𞥃𞥋𞸀𞸁-𞸃𞸅-𞸟𞸡-𞸢𞸤𞸧𞸩-𞸲𞸴-𞸷𞸹𞸻𞹂𞹇𞹉𞹋𞹍𞹎-𞹏𞹑-𞹒𞹔𞹗𞹙𞹛𞹝𞹟𞹡𞹢𞹤𞹧-𞹪𞹬-𞹲𞹴-𞹷𞹹-𞹼𞹾𞺀𞺁-𞺉𞺋-𞺛𞺡-𞺣𞺥-𞺩𞺫-𞺻𠀀-𪛟𪜀-𫠝𫠠-𬺭𬺰-𮯠𮯰-𮹝丽-𪘀𰀀-𱍊𱍐-𳑹0-9٠-٩۰-۹߀-߉०-९০-৯੦-੯૦-૯୦-୯௦-௯౦-౯೦-೯൦-൯෦-෯๐-๙໐-໙༠-༩၀-၉႐-႙០-៩᠐-᠙᥆-᥏᧐-᧙᪀-᪉᪐-᪙᭐-᭙᮰-᮹᱀-᱉᱐-᱙꘠-꘩꣐-꣙꤀-꤉꧐-꧙꧰-꧹꩐-꩙꯰-꯹０-９𐒠-𐒩𐴰-𐴹𐵀-𐵉𑁦-𑁯𑃰-𑃹𑄶-𑄿𑇐-𑇙𑋰-𑋹𑑐-𑑙𑓐-𑓙𑙐-𑙙𑛀-𑛉𑛐-𑛣𑜰-𑜹𑣠-𑣩𑥐-𑥙𑯰-𑯹𑱐-𑱙𑵐-𑵙𑶠-𑶩𑷠-𑷩𑽐-𑽙𖄰-𖄹𖩠-𖩩𖫀-𖫉𖭐-𖭙𖵰-𖵹𜳰-𜳹𝟎-𝟿𞅀-𞅉𞋰-𞋹𞓰-𞓹𞗱-𞗺𞥐-𞥙🯰-🯹]+',' ','g'))
$$;
CREATE OR REPLACE FUNCTION ether_queue_stored_posting_frequency() RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
 PERFORM catalog_queue_commit(current_schema());
END $$;
CREATE OR REPLACE FUNCTION ether_refresh_search_impact() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 UPDATE catalog_search_postings SET band=ether_search_band(CAST(NEW.popularity AS DOUBLE PRECISION),NEW.vote_count),impact=ether_search_rank(CAST(NEW.popularity AS DOUBLE PRECISION),NEW.vote_count),
 year=NEW.year,undated=CASE WHEN NEW.released_ts=0 AND NEW.release_epoch<>1 AND NEW.manual_type='' THEN 1 ELSE 0 END WHERE key=NEW.key AND substr(gram,1,2)<>'f:';
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_search_band(pop double precision, votes bigint) RETURNS integer
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    AS $$
 SELECT CAST(FLOOR(100.0*ether_search_impact(pop,votes)+1e-9) AS INTEGER)
$$;
CREATE OR REPLACE FUNCTION ether_search_impact(pop double precision, votes bigint) RETURNS double precision
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    AS $$
 SELECT 0.02*least(1,log(1+greatest(0,pop::real::double precision))/2.5)
      + 0.08*least(1,log(1+greatest(0,votes::double precision))/4.6)
$$;
CREATE OR REPLACE FUNCTION ether_search_lower(text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    AS $_$
 SELECT CASE WHEN octet_length($1)=length($1)
 THEN translate($1,'ABCDEFGHIJKLMNOPQRSTUVWXYZ','abcdefghijklmnopqrstuvwxyz')
 ELSE translate($1,'ABCDEFGHIJKLMNOPQRSTUVWXYZÀÁÂÃÄÅÆÇÈÉÊËÌÍÎÏÐÑÒÓÔÕÖØÙÚÛÜÝÞĀĂĄĆĈĊČĎĐĒĔĖĘĚĜĞĠĢĤĦĨĪĬĮİĲĴĶĹĻĽĿŁŃŅŇŊŌŎŐŒŔŖŘŚŜŞŠŢŤŦŨŪŬŮŰŲŴŶŸŹŻŽƁƂƄƆƇƉƊƋƎƏƐƑƓƔƖƗƘƜƝƟƠƢƤƦƧƩƬƮƯƱƲƳƵƷƸƼǄǅǇǈǊǋǍǏǑǓǕǗǙǛǞǠǢǤǦǨǪǬǮǱǲǴǶǷǸǺǼǾȀȂȄȆȈȊȌȎȐȒȔȖȘȚȜȞȠȢȤȦȨȪȬȮȰȲȺȻȽȾɁɃɄɅɆɈɊɌɎͰͲͶͿΆΈΉΊΌΎΏΑΒΓΔΕΖΗΘΙΚΛΜΝΞΟΠΡΣΤΥΦΧΨΩΪΫϏϘϚϜϞϠϢϤϦϨϪϬϮϴϷϹϺϽϾϿЀЁЂЃЄЅІЇЈЉЊЋЌЍЎЏАБВГДЕЖЗИЙКЛМНОПРСТУФХЦЧШЩЪЫЬЭЮЯѠѢѤѦѨѪѬѮѰѲѴѶѸѺѼѾҀҊҌҎҐҒҔҖҘҚҜҞҠҢҤҦҨҪҬҮҰҲҴҶҸҺҼҾӀӁӃӅӇӉӋӍӐӒӔӖӘӚӜӞӠӢӤӦӨӪӬӮӰӲӴӶӸӺӼӾԀԂԄԆԈԊԌԎԐԒԔԖԘԚԜԞԠԢԤԦԨԪԬԮԱԲԳԴԵԶԷԸԹԺԻԼԽԾԿՀՁՂՃՄՅՆՇՈՉՊՋՌՍՎՏՐՑՒՓՔՕՖႠႡႢႣႤႥႦႧႨႩႪႫႬႭႮႯႰႱႲႳႴႵႶႷႸႹႺႻႼႽႾႿჀჁჂჃჄჅჇჍᎠᎡᎢᎣᎤᎥᎦᎧᎨᎩᎪᎫᎬᎭᎮᎯᎰᎱᎲᎳᎴᎵᎶᎷᎸᎹᎺᎻᎼᎽᎾᎿᏀᏁᏂᏃᏄᏅᏆᏇᏈᏉᏊᏋᏌᏍᏎᏏᏐᏑᏒᏓᏔᏕᏖᏗᏘᏙᏚᏛᏜᏝᏞᏟᏠᏡᏢᏣᏤᏥᏦᏧᏨᏩᏪᏫᏬᏭᏮᏯᏰᏱᏲᏳᏴᏵᲉᲐᲑᲒᲓᲔᲕᲖᲗᲘᲙᲚᲛᲜᲝᲞᲟᲠᲡᲢᲣᲤᲥᲦᲧᲨᲩᲪᲫᲬᲭᲮᲯᲰᲱᲲᲳᲴᲵᲶᲷᲸᲹᲺᲽᲾᲿḀḂḄḆḈḊḌḎḐḒḔḖḘḚḜḞḠḢḤḦḨḪḬḮḰḲḴḶḸḺḼḾṀṂṄṆṈṊṌṎṐṒṔṖṘṚṜṞṠṢṤṦṨṪṬṮṰṲṴṶṸṺṼṾẀẂẄẆẈẊẌẎẐẒẔẞẠẢẤẦẨẪẬẮẰẲẴẶẸẺẼẾỀỂỄỆỈỊỌỎỐỒỔỖỘỚỜỞỠỢỤỦỨỪỬỮỰỲỴỶỸỺỼỾἈἉἊἋἌἍἎἏἘἙἚἛἜἝἨἩἪἫἬἭἮἯἸἹἺἻἼἽἾἿὈὉὊὋὌὍὙὛὝὟὨὩὪὫὬὭὮὯᾈᾉᾊᾋᾌᾍᾎᾏᾘᾙᾚᾛᾜᾝᾞᾟᾨᾩᾪᾫᾬᾭᾮᾯᾸᾹᾺΆᾼῈΈῊΉῌῘῙῚΊῨῩῪΎῬῸΌῺΏῼΩKÅℲⅠⅡⅢⅣⅤⅥⅦⅧⅨⅩⅪⅫⅬⅭⅮⅯↃⒶⒷⒸⒹⒺⒻⒼⒽⒾⒿⓀⓁⓂⓃⓄⓅⓆⓇⓈⓉⓊⓋⓌⓍⓎⓏⰀⰁⰂⰃⰄⰅⰆⰇⰈⰉⰊⰋⰌⰍⰎⰏⰐⰑⰒⰓⰔⰕⰖⰗⰘⰙⰚⰛⰜⰝⰞⰟⰠⰡⰢⰣⰤⰥⰦⰧⰨⰩⰪⰫⰬⰭⰮⰯⱠⱢⱣⱤⱧⱩⱫⱭⱮⱯⱰⱲⱵⱾⱿⲀⲂⲄⲆⲈⲊⲌⲎⲐⲒⲔⲖⲘⲚⲜⲞⲠⲢⲤⲦⲨⲪⲬⲮⲰⲲⲴⲶⲸⲺⲼⲾⳀⳂⳄⳆⳈⳊⳌⳎⳐⳒⳔⳖⳘⳚⳜⳞⳠⳢⳫⳭⳲꙀꙂꙄꙆꙈꙊꙌꙎꙐꙒꙔꙖꙘꙚꙜꙞꙠꙢꙤꙦꙨꙪꙬꚀꚂꚄꚆꚈꚊꚌꚎꚐꚒꚔꚖꚘꚚꜢꜤꜦꜨꜪꜬꜮꜲꜴꜶꜸꜺꜼꜾꝀꝂꝄꝆꝈꝊꝌꝎꝐꝒꝔꝖꝘꝚꝜꝞꝠꝢꝤꝦꝨꝪꝬꝮꝹꝻꝽꝾꞀꞂꞄꞆꞋꞍꞐꞒꞖꞘꞚꞜꞞꞠꞢꞤꞦꞨꞪꞫꞬꞭꞮꞰꞱꞲꞳꞴꞶꞸꞺꞼꞾꟀꟂꟄꟅꟆꟇꟉꟋꟌ꟎Ꟑ꟒꟔ꟖꟘꟚꟜꟵＡＢＣＤＥＦＧＨＩＪＫＬＭＮＯＰＱＲＳＴＵＶＷＸＹＺ𐐀𐐁𐐂𐐃𐐄𐐅𐐆𐐇𐐈𐐉𐐊𐐋𐐌𐐍𐐎𐐏𐐐𐐑𐐒𐐓𐐔𐐕𐐖𐐗𐐘𐐙𐐚𐐛𐐜𐐝𐐞𐐟𐐠𐐡𐐢𐐣𐐤𐐥𐐦𐐧𐒰𐒱𐒲𐒳𐒴𐒵𐒶𐒷𐒸𐒹𐒺𐒻𐒼𐒽𐒾𐒿𐓀𐓁𐓂𐓃𐓄𐓅𐓆𐓇𐓈𐓉𐓊𐓋𐓌𐓍𐓎𐓏𐓐𐓑𐓒𐓓𐕰𐕱𐕲𐕳𐕴𐕵𐕶𐕷𐕸𐕹𐕺𐕼𐕽𐕾𐕿𐖀𐖁𐖂𐖃𐖄𐖅𐖆𐖇𐖈𐖉𐖊𐖌𐖍𐖎𐖏𐖐𐖑𐖒𐖔𐖕𐲀𐲁𐲂𐲃𐲄𐲅𐲆𐲇𐲈𐲉𐲊𐲋𐲌𐲍𐲎𐲏𐲐𐲑𐲒𐲓𐲔𐲕𐲖𐲗𐲘𐲙𐲚𐲛𐲜𐲝𐲞𐲟𐲠𐲡𐲢𐲣𐲤𐲥𐲦𐲧𐲨𐲩𐲪𐲫𐲬𐲭𐲮𐲯𐲰𐲱𐲲𐵐𐵑𐵒𐵓𐵔𐵕𐵖𐵗𐵘𐵙𐵚𐵛𐵜𐵝𐵞𐵟𐵠𐵡𐵢𐵣𐵤𐵥𑢠𑢡𑢢𑢣𑢤𑢥𑢦𑢧𑢨𑢩𑢪𑢫𑢬𑢭𑢮𑢯𑢰𑢱𑢲𑢳𑢴𑢵𑢶𑢷𑢸𑢹𑢺𑢻𑢼𑢽𑢾𑢿𖹀𖹁𖹂𖹃𖹄𖹅𖹆𖹇𖹈𖹉𖹊𖹋𖹌𖹍𖹎𖹏𖹐𖹑𖹒𖹓𖹔𖹕𖹖𖹗𖹘𖹙𖹚𖹛𖹜𖹝𖹞𖹟𖺠𖺡𖺢𖺣𖺤𖺥𖺦𖺧𖺨𖺩𖺪𖺫𖺬𖺭𖺮𖺯𖺰𖺱𖺲𖺳𖺴𖺵𖺶𖺷𖺸𞤀𞤁𞤂𞤃𞤄𞤅𞤆𞤇𞤈𞤉𞤊𞤋𞤌𞤍𞤎𞤏𞤐𞤑𞤒𞤓𞤔𞤕𞤖𞤗𞤘𞤙𞤚𞤛𞤜𞤝𞤞𞤟𞤠𞤡','abcdefghijklmnopqrstuvwxyzàáâãäåæçèéêëìíîïðñòóôõöøùúûüýþāăąćĉċčďđēĕėęěĝğġģĥħĩīĭįiĳĵķĺļľŀłńņňŋōŏőœŕŗřśŝşšţťŧũūŭůűųŵŷÿźżžɓƃƅɔƈɖɗƌǝəɛƒɠɣɩɨƙɯɲɵơƣƥʀƨʃƭʈưʊʋƴƶʒƹƽǆǆǉǉǌǌǎǐǒǔǖǘǚǜǟǡǣǥǧǩǫǭǯǳǳǵƕƿǹǻǽǿȁȃȅȇȉȋȍȏȑȓȕȗșțȝȟƞȣȥȧȩȫȭȯȱȳⱥȼƚⱦɂƀʉʌɇɉɋɍɏͱͳͷϳάέήίόύώαβγδεζηθικλμνξοπρστυφχψωϊϋϗϙϛϝϟϡϣϥϧϩϫϭϯθϸϲϻͻͼͽѐёђѓєѕіїјљњћќѝўџабвгдежзийклмнопрстуфхцчшщъыьэюяѡѣѥѧѩѫѭѯѱѳѵѷѹѻѽѿҁҋҍҏґғҕҗҙқҝҟҡңҥҧҩҫҭүұҳҵҷҹһҽҿӏӂӄӆӈӊӌӎӑӓӕӗәӛӝӟӡӣӥӧөӫӭӯӱӳӵӷӹӻӽӿԁԃԅԇԉԋԍԏԑԓԕԗԙԛԝԟԡԣԥԧԩԫԭԯաբգդեզէըթժիլխծկհձղճմյնշոչպջռսվտրցւփքօֆⴀⴁⴂⴃⴄⴅⴆⴇⴈⴉⴊⴋⴌⴍⴎⴏⴐⴑⴒⴓⴔⴕⴖⴗⴘⴙⴚⴛⴜⴝⴞⴟⴠⴡⴢⴣⴤⴥⴧⴭꭰꭱꭲꭳꭴꭵꭶꭷꭸꭹꭺꭻꭼꭽꭾꭿꮀꮁꮂꮃꮄꮅꮆꮇꮈꮉꮊꮋꮌꮍꮎꮏꮐꮑꮒꮓꮔꮕꮖꮗꮘꮙꮚꮛꮜꮝꮞꮟꮠꮡꮢꮣꮤꮥꮦꮧꮨꮩꮪꮫꮬꮭꮮꮯꮰꮱꮲꮳꮴꮵꮶꮷꮸꮹꮺꮻꮼꮽꮾꮿᏸᏹᏺᏻᏼᏽᲊაბგდევზთიკლმნოპჟრსტუფქღყშჩცძწჭხჯჰჱჲჳჴჵჶჷჸჹჺჽჾჿḁḃḅḇḉḋḍḏḑḓḕḗḙḛḝḟḡḣḥḧḩḫḭḯḱḳḵḷḹḻḽḿṁṃṅṇṉṋṍṏṑṓṕṗṙṛṝṟṡṣṥṧṩṫṭṯṱṳṵṷṹṻṽṿẁẃẅẇẉẋẍẏẑẓẕßạảấầẩẫậắằẳẵặẹẻẽếềểễệỉịọỏốồổỗộớờởỡợụủứừửữựỳỵỷỹỻỽỿἀἁἂἃἄἅἆἇἐἑἒἓἔἕἠἡἢἣἤἥἦἧἰἱἲἳἴἵἶἷὀὁὂὃὄὅὑὓὕὗὠὡὢὣὤὥὦὧᾀᾁᾂᾃᾄᾅᾆᾇᾐᾑᾒᾓᾔᾕᾖᾗᾠᾡᾢᾣᾤᾥᾦᾧᾰᾱὰάᾳὲέὴήῃῐῑὶίῠῡὺύῥὸόὼώῳωkåⅎⅰⅱⅲⅳⅴⅵⅶⅷⅸⅹⅺⅻⅼⅽⅾⅿↄⓐⓑⓒⓓⓔⓕⓖⓗⓘⓙⓚⓛⓜⓝⓞⓟⓠⓡⓢⓣⓤⓥⓦⓧⓨⓩⰰⰱⰲⰳⰴⰵⰶⰷⰸⰹⰺⰻⰼⰽⰾⰿⱀⱁⱂⱃⱄⱅⱆⱇⱈⱉⱊⱋⱌⱍⱎⱏⱐⱑⱒⱓⱔⱕⱖⱗⱘⱙⱚⱛⱜⱝⱞⱟⱡɫᵽɽⱨⱪⱬɑɱɐɒⱳⱶȿɀⲁⲃⲅⲇⲉⲋⲍⲏⲑⲓⲕⲗⲙⲛⲝⲟⲡⲣⲥⲧⲩⲫⲭⲯⲱⲳⲵⲷⲹⲻⲽⲿⳁⳃⳅⳇⳉⳋⳍⳏⳑⳓⳕⳗⳙⳛⳝⳟⳡⳣⳬⳮⳳꙁꙃꙅꙇꙉꙋꙍꙏꙑꙓꙕꙗꙙꙛꙝꙟꙡꙣꙥꙧꙩꙫꙭꚁꚃꚅꚇꚉꚋꚍꚏꚑꚓꚕꚗꚙꚛꜣꜥꜧꜩꜫꜭꜯꜳꜵꜷꜹꜻꜽꜿꝁꝃꝅꝇꝉꝋꝍꝏꝑꝓꝕꝗꝙꝛꝝꝟꝡꝣꝥꝧꝩꝫꝭꝯꝺꝼᵹꝿꞁꞃꞅꞇꞌɥꞑꞓꞗꞙꞛꞝꞟꞡꞣꞥꞧꞩɦɜɡɬɪʞʇʝꭓꞵꞷꞹꞻꞽꞿꟁꟃꞔʂᶎꟈꟊɤꟍ꟏ꟑꟓꟕꟗꟙꟛƛꟶａｂｃｄｅｆｇｈｉｊｋｌｍｎｏｐｑｒｓｔｕｖｗｘｙｚ𐐨𐐩𐐪𐐫𐐬𐐭𐐮𐐯𐐰𐐱𐐲𐐳𐐴𐐵𐐶𐐷𐐸𐐹𐐺𐐻𐐼𐐽𐐾𐐿𐑀𐑁𐑂𐑃𐑄𐑅𐑆𐑇𐑈𐑉𐑊𐑋𐑌𐑍𐑎𐑏𐓘𐓙𐓚𐓛𐓜𐓝𐓞𐓟𐓠𐓡𐓢𐓣𐓤𐓥𐓦𐓧𐓨𐓩𐓪𐓫𐓬𐓭𐓮𐓯𐓰𐓱𐓲𐓳𐓴𐓵𐓶𐓷𐓸𐓹𐓺𐓻𐖗𐖘𐖙𐖚𐖛𐖜𐖝𐖞𐖟𐖠𐖡𐖣𐖤𐖥𐖦𐖧𐖨𐖩𐖪𐖫𐖬𐖭𐖮𐖯𐖰𐖱𐖳𐖴𐖵𐖶𐖷𐖸𐖹𐖻𐖼𐳀𐳁𐳂𐳃𐳄𐳅𐳆𐳇𐳈𐳉𐳊𐳋𐳌𐳍𐳎𐳏𐳐𐳑𐳒𐳓𐳔𐳕𐳖𐳗𐳘𐳙𐳚𐳛𐳜𐳝𐳞𐳟𐳠𐳡𐳢𐳣𐳤𐳥𐳦𐳧𐳨𐳩𐳪𐳫𐳬𐳭𐳮𐳯𐳰𐳱𐳲𐵰𐵱𐵲𐵳𐵴𐵵𐵶𐵷𐵸𐵹𐵺𐵻𐵼𐵽𐵾𐵿𐶀𐶁𐶂𐶃𐶄𐶅𑣀𑣁𑣂𑣃𑣄𑣅𑣆𑣇𑣈𑣉𑣊𑣋𑣌𑣍𑣎𑣏𑣐𑣑𑣒𑣓𑣔𑣕𑣖𑣗𑣘𑣙𑣚𑣛𑣜𑣝𑣞𑣟𖹠𖹡𖹢𖹣𖹤𖹥𖹦𖹧𖹨𖹩𖹪𖹫𖹬𖹭𖹮𖹯𖹰𖹱𖹲𖹳𖹴𖹵𖹶𖹷𖹸𖹹𖹺𖹻𖹼𖹽𖹾𖹿𖺻𖺼𖺽𖺾𖺿𖻀𖻁𖻂𖻃𖻄𖻅𖻆𖻇𖻈𖻉𖻊𖻋𖻌𖻍𖻎𖻏𖻐𖻑𖻒𖻓𞤢𞤣𞤤𞤥𞤦𞤧𞤨𞤩𞤪𞤫𞤬𞤭𞤮𞤯𞤰𞤱𞤲𞤳𞤴𞤵𞤶𞤷𞤸𞤹𞤺𞤻𞤼𞤽𞤾𞤿𞥀𞥁𞥂𞥃') END
$_$;
CREATE OR REPLACE FUNCTION ether_search_rank(pop double precision, votes bigint) RETURNS integer
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    AS $$
 SELECT CAST(FLOOR(1000.0*ether_search_impact(pop,votes)+1e-9) AS INTEGER)
$$;
CREATE OR REPLACE FUNCTION ether_sync_search_alias() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='UPDATE' AND OLD.old_key=NEW.old_key THEN RETURN NULL; END IF;
 IF TG_OP<>'DELETE' THEN
  DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:';
 END IF;
 IF TG_OP<>'INSERT' THEN
  DELETE FROM catalog_search_postings WHERE (key=OLD.old_key) AND substr(gram,1,2)<>'f:' AND (key,gram COLLATE "C") NOT IN (SELECT next_postings.key,next_postings.gram COLLATE "C" FROM (SELECT (term.gram COLLATE "C") AS gram,n.key AS key,MIN(term.tier) AS tier,t.type AS kind,t.year AS year,CASE WHEN t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type='' THEN 1 ELSE 0 END AS undated,ether_search_band(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS band,ether_search_rank(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS impact FROM (SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick FROM catalog_search_lexemes n WHERE n.key=OLD.old_key AND n.field<4 AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=n.key LIMIT 1 OFFSET 0)) named WHERE pick=1) distinct_names WHERE ordinal<=24) n JOIN catalog_titles t ON t.key=n.key CROSS JOIN LATERAL ether_lexeme_terms(n.words,false) AS term GROUP BY (term.gram COLLATE "C"),n.key,t.type,t.year,t.released_ts,t.release_epoch,t.manual_type,t.popularity,t.vote_count) next_postings);
INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band,impact) SELECT (term.gram COLLATE "C") AS gram,n.key AS key,MIN(term.tier) AS tier,t.type AS kind,t.year AS year,CASE WHEN t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type='' THEN 1 ELSE 0 END AS undated,ether_search_band(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS band,ether_search_rank(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS impact FROM (SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick FROM catalog_search_lexemes n WHERE n.key=OLD.old_key AND n.field<4 AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=n.key LIMIT 1 OFFSET 0)) named WHERE pick=1) distinct_names WHERE ordinal<=24) n JOIN catalog_titles t ON t.key=n.key CROSS JOIN LATERAL ether_lexeme_terms(n.words,false) AS term GROUP BY (term.gram COLLATE "C"),n.key,t.type,t.year,t.released_ts,t.release_epoch,t.manual_type,t.popularity,t.vote_count ORDER BY 1,2 ON CONFLICT(gram,key) DO UPDATE SET tier=excluded.tier,kind=excluded.kind,year=excluded.year,undated=excluded.undated,band=excluded.band,impact=excluded.impact WHERE (catalog_search_postings.tier,catalog_search_postings.kind,catalog_search_postings.year,catalog_search_postings.undated,catalog_search_postings.band,catalog_search_postings.impact) IS DISTINCT FROM (excluded.tier,excluded.kind,excluded.year,excluded.undated,excluded.band,excluded.impact);

 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_sync_search_franchise_member() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.key,OLD.type COLLATE "C",OLD.adult,OLD.collection_id) IS NOT DISTINCT FROM
     (NEW.key,NEW.type COLLATE "C",NEW.adult,NEW.collection_id) THEN RETURN NULL; END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN
  IF OLD.collection_id>0 THEN DELETE FROM catalog_search_franchise_members WHERE key=OLD.key; END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  IF NEW.type COLLATE "C"='movie' AND NEW.adult=0 AND NEW.collection_id>0 THEN
   INSERT INTO catalog_search_franchise_members(key,collection_id) VALUES(NEW.key,NEW.collection_id)
   ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id;
  END IF;
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_sync_stored_alternate_lexeme() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.key,OLD.title COLLATE "C") IS NOT DISTINCT FROM (NEW.key,NEW.title COLLATE "C") THEN
   RETURN NULL;
  END IF;
  PERFORM key FROM catalog_titles WHERE key IN (OLD.key,NEW.key) ORDER BY key FOR NO KEY UPDATE;
 ELSIF TG_OP='INSERT' THEN
  PERFORM key FROM catalog_titles WHERE key=NEW.key FOR NO KEY UPDATE;
 ELSE
  PERFORM key FROM catalog_titles WHERE key=OLD.key FOR NO KEY UPDATE;
 END IF;
 IF TG_OP<>'INSERT' THEN
  DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title COLLATE "C";
  IF TG_OP='DELETE' OR OLD.key<>NEW.key THEN
   DELETE FROM catalog_search_postings WHERE (key=OLD.key) AND substr(gram,1,2)<>'f:' AND (key,gram COLLATE "C") NOT IN (SELECT next_postings.key,next_postings.gram COLLATE "C" FROM (SELECT (term.gram COLLATE "C") AS gram,n.key AS key,MIN(term.tier) AS tier,t.type AS kind,t.year AS year,CASE WHEN t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type='' THEN 1 ELSE 0 END AS undated,ether_search_band(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS band,ether_search_rank(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS impact FROM (SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick FROM catalog_search_lexemes n WHERE n.key=OLD.key AND n.field<4 AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=n.key LIMIT 1 OFFSET 0)) named WHERE pick=1) distinct_names WHERE ordinal<=24) n JOIN catalog_titles t ON t.key=n.key CROSS JOIN LATERAL ether_lexeme_terms(n.words,false) AS term GROUP BY (term.gram COLLATE "C"),n.key,t.type,t.year,t.released_ts,t.release_epoch,t.manual_type,t.popularity,t.vote_count) next_postings);
INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band,impact) SELECT (term.gram COLLATE "C") AS gram,n.key AS key,MIN(term.tier) AS tier,t.type AS kind,t.year AS year,CASE WHEN t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type='' THEN 1 ELSE 0 END AS undated,ether_search_band(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS band,ether_search_rank(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS impact FROM (SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick FROM catalog_search_lexemes n WHERE n.key=OLD.key AND n.field<4 AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=n.key LIMIT 1 OFFSET 0)) named WHERE pick=1) distinct_names WHERE ordinal<=24) n JOIN catalog_titles t ON t.key=n.key CROSS JOIN LATERAL ether_lexeme_terms(n.words,false) AS term GROUP BY (term.gram COLLATE "C"),n.key,t.type,t.year,t.released_ts,t.release_epoch,t.manual_type,t.popularity,t.vote_count ORDER BY 1,2 ON CONFLICT(gram,key) DO UPDATE SET tier=excluded.tier,kind=excluded.kind,year=excluded.year,undated=excluded.undated,band=excluded.band,impact=excluded.impact WHERE (catalog_search_postings.tier,catalog_search_postings.kind,catalog_search_postings.year,catalog_search_postings.undated,catalog_search_postings.band,catalog_search_postings.impact) IS DISTINCT FROM (excluded.tier,excluded.kind,excluded.year,excluded.undated,excluded.band,excluded.impact);

  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  INSERT INTO catalog_search_lexemes(key,field,name,words)
		SELECT key,field,name,ether_lexeme_words(name) FROM (SELECT a.key,3 AS field,a.title AS name FROM catalog_alt_titles a
		JOIN catalog_titles t ON t.key=a.key WHERE t.adult=0
		AND t.type IN ('movie','show','season','episode') AND (a.key=NEW.key AND a.title=NEW.title COLLATE "C")) AS names
		WHERE name COLLATE "C"<>'' ON CONFLICT(key,field,name) DO NOTHING;DELETE FROM catalog_search_postings WHERE (key=NEW.key) AND substr(gram,1,2)<>'f:' AND (key,gram COLLATE "C") NOT IN (SELECT next_postings.key,next_postings.gram COLLATE "C" FROM (SELECT (term.gram COLLATE "C") AS gram,n.key AS key,MIN(term.tier) AS tier,t.type AS kind,t.year AS year,CASE WHEN t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type='' THEN 1 ELSE 0 END AS undated,ether_search_band(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS band,ether_search_rank(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS impact FROM (SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick FROM catalog_search_lexemes n WHERE n.key=NEW.key AND n.field<4 AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=n.key LIMIT 1 OFFSET 0)) named WHERE pick=1) distinct_names WHERE ordinal<=24) n JOIN catalog_titles t ON t.key=n.key CROSS JOIN LATERAL ether_lexeme_terms(n.words,false) AS term GROUP BY (term.gram COLLATE "C"),n.key,t.type,t.year,t.released_ts,t.release_epoch,t.manual_type,t.popularity,t.vote_count) next_postings);
INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band,impact) SELECT (term.gram COLLATE "C") AS gram,n.key AS key,MIN(term.tier) AS tier,t.type AS kind,t.year AS year,CASE WHEN t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type='' THEN 1 ELSE 0 END AS undated,ether_search_band(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS band,ether_search_rank(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS impact FROM (SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick FROM catalog_search_lexemes n WHERE n.key=NEW.key AND n.field<4 AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=n.key LIMIT 1 OFFSET 0)) named WHERE pick=1) distinct_names WHERE ordinal<=24) n JOIN catalog_titles t ON t.key=n.key CROSS JOIN LATERAL ether_lexeme_terms(n.words,false) AS term GROUP BY (term.gram COLLATE "C"),n.key,t.type,t.year,t.released_ts,t.release_epoch,t.manual_type,t.popularity,t.vote_count ORDER BY 1,2 ON CONFLICT(gram,key) DO UPDATE SET tier=excluded.tier,kind=excluded.kind,year=excluded.year,undated=excluded.undated,band=excluded.band,impact=excluded.impact WHERE (catalog_search_postings.tier,catalog_search_postings.kind,catalog_search_postings.year,catalog_search_postings.undated,catalog_search_postings.band,catalog_search_postings.impact) IS DISTINCT FROM (excluded.tier,excluded.kind,excluded.year,excluded.undated,excluded.band,excluded.impact);

 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_sync_stored_franchise_lexeme() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.collection_id,OLD.name COLLATE "C",OLD.member_count>=2) IS NOT DISTINCT FROM
     (NEW.collection_id,NEW.name COLLATE "C",NEW.member_count>=2) THEN RETURN NULL; END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN
  DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5;
  IF TG_OP='DELETE' OR OLD.collection_id<>NEW.collection_id THEN
   DELETE FROM catalog_search_postings WHERE key=OLD.collection_id AND substr(gram,1,2)='f:';
  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  INSERT INTO catalog_search_lexemes(key,field,name,words)
		SELECT key,field,name,ether_lexeme_words(name) FROM (SELECT f.collection_id AS key,5 AS field,f.name FROM catalog_franchises f WHERE f.member_count>=2 AND (f.collection_id=NEW.collection_id)) AS names
		WHERE name COLLATE "C"<>'' ON CONFLICT(key,field,name) DO NOTHING;DELETE FROM catalog_search_postings WHERE (key=NEW.collection_id) AND substr(gram,1,2)='f:' AND (key,gram COLLATE "C") NOT IN (SELECT next_postings.key,next_postings.gram COLLATE "C" FROM (SELECT (term.gram COLLATE "C") AS gram,n.key AS key,MIN(term.tier) AS tier,'' AS kind,0 AS year,0 AS undated,0 AS band,0 AS impact FROM (SELECT key,CASE WHEN substr(words,length(words)-10) COLLATE "C"=' collection' THEN substr(words,1,length(words)-11) ELSE words END AS words FROM catalog_search_lexemes n WHERE n.key=NEW.collection_id AND n.field=5) n CROSS JOIN LATERAL ether_lexeme_terms(n.words,true) AS term GROUP BY (term.gram COLLATE "C"),n.key) next_postings);
INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band,impact) SELECT (term.gram COLLATE "C") AS gram,n.key AS key,MIN(term.tier) AS tier,'' AS kind,0 AS year,0 AS undated,0 AS band,0 AS impact FROM (SELECT key,CASE WHEN substr(words,length(words)-10) COLLATE "C"=' collection' THEN substr(words,1,length(words)-11) ELSE words END AS words FROM catalog_search_lexemes n WHERE n.key=NEW.collection_id AND n.field=5) n CROSS JOIN LATERAL ether_lexeme_terms(n.words,true) AS term GROUP BY (term.gram COLLATE "C"),n.key ORDER BY 1,2 ON CONFLICT(gram,key) DO UPDATE SET tier=excluded.tier,kind=excluded.kind,year=excluded.year,undated=excluded.undated,band=excluded.band,impact=excluded.impact WHERE (catalog_search_postings.tier,catalog_search_postings.kind,catalog_search_postings.year,catalog_search_postings.undated,catalog_search_postings.band,catalog_search_postings.impact) IS DISTINCT FROM (excluded.tier,excluded.kind,excluded.year,excluded.undated,excluded.band,excluded.impact);

 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_sync_stored_posting_frequency_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 INSERT INTO catalog_search_frequency_delta(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
 SELECT gram,-COUNT(*),-COUNT(*) FILTER (WHERE kind='movie'),-COUNT(*) FILTER (WHERE kind='show'),
  -COUNT(*) FILTER (WHERE kind='season'),-COUNT(*) FILTER (WHERE kind='episode'),
  -COALESCE(SUM(undated) FILTER (WHERE kind='movie'),0),-COALESCE(SUM(undated) FILTER (WHERE kind='show'),0)
 FROM ether_removed_postings GROUP BY gram;
 IF FOUND THEN PERFORM ether_queue_stored_posting_frequency(); END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_sync_stored_posting_frequency_insert() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 INSERT INTO catalog_search_frequency_delta(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
 SELECT gram,COUNT(*),COUNT(*) FILTER (WHERE kind='movie'),COUNT(*) FILTER (WHERE kind='show'),
  COUNT(*) FILTER (WHERE kind='season'),COUNT(*) FILTER (WHERE kind='episode'),
  COALESCE(SUM(undated) FILTER (WHERE kind='movie'),0),COALESCE(SUM(undated) FILTER (WHERE kind='show'),0)
 FROM ether_added_postings GROUP BY gram;
 IF FOUND THEN PERFORM ether_queue_stored_posting_frequency(); END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_sync_stored_posting_frequency_update() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 INSERT INTO catalog_search_frequency_delta(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
 SELECT n.gram,0,
  SUM(CASE WHEN n.kind='movie' THEN 1 ELSE 0 END-CASE WHEN o.kind='movie' THEN 1 ELSE 0 END),
  SUM(CASE WHEN n.kind='show' THEN 1 ELSE 0 END-CASE WHEN o.kind='show' THEN 1 ELSE 0 END),
  SUM(CASE WHEN n.kind='season' THEN 1 ELSE 0 END-CASE WHEN o.kind='season' THEN 1 ELSE 0 END),
  SUM(CASE WHEN n.kind='episode' THEN 1 ELSE 0 END-CASE WHEN o.kind='episode' THEN 1 ELSE 0 END),
  SUM(CASE WHEN n.kind='movie' THEN n.undated ELSE 0 END-CASE WHEN o.kind='movie' THEN o.undated ELSE 0 END),
  SUM(CASE WHEN n.kind='show' THEN n.undated ELSE 0 END-CASE WHEN o.kind='show' THEN o.undated ELSE 0 END)
 FROM ether_old_postings o JOIN ether_new_postings n ON n.gram=o.gram AND n.key=o.key
 WHERE o.kind<>n.kind OR o.undated<>n.undated GROUP BY n.gram;
 IF FOUND THEN PERFORM ether_queue_stored_posting_frequency(); END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION ether_sync_stored_title_lexemes() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.key,OLD.type COLLATE "C",OLD.adult,OLD.title COLLATE "C",OLD.original_title COLLATE "C",
      OLD.english_title COLLATE "C",OLD.collection_name COLLATE "C") IS NOT DISTINCT FROM
     (NEW.key,NEW.type COLLATE "C",NEW.adult,NEW.title COLLATE "C",NEW.original_title COLLATE "C",
      NEW.english_title COLLATE "C",NEW.collection_name COLLATE "C") THEN
   RETURN NULL;
  END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN
  DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5;
  IF TG_OP='DELETE' OR OLD.key<>NEW.key THEN
   DELETE FROM catalog_search_postings WHERE key=OLD.key AND substr(gram,1,2)<>'f:';
  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  INSERT INTO catalog_search_lexemes(key,field,name,words)
		SELECT key,field,name,ether_lexeme_words(name) FROM (SELECT t.key,n.field,CASE n.field WHEN 0 THEN t.title WHEN 1 THEN t.original_title
		WHEN 2 THEN t.english_title ELSE t.collection_name END AS name
		FROM catalog_titles t CROSS JOIN (
			SELECT 0 AS field UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 4
		) n WHERE t.adult=0 AND t.type IN ('movie','show','season','episode') AND (t.key=NEW.key) UNION ALL SELECT a.key,3 AS field,a.title AS name FROM catalog_alt_titles a
		JOIN catalog_titles t ON t.key=a.key WHERE t.adult=0
		AND t.type IN ('movie','show','season','episode') AND (a.key=NEW.key) UNION ALL SELECT f.collection_id AS key,5 AS field,f.name FROM catalog_franchises f WHERE f.member_count>=2 AND (EXISTS (SELECT 1 FROM catalog_titles t WHERE t.collection_id=f.collection_id AND (t.key=NEW.key) LIMIT 1 OFFSET 0))) AS names
		WHERE name COLLATE "C"<>'' ON CONFLICT(key,field,name) DO NOTHING;DELETE FROM catalog_search_postings WHERE (key=NEW.key) AND substr(gram,1,2)<>'f:' AND (key,gram COLLATE "C") NOT IN (SELECT next_postings.key,next_postings.gram COLLATE "C" FROM (SELECT (term.gram COLLATE "C") AS gram,n.key AS key,MIN(term.tier) AS tier,t.type AS kind,t.year AS year,CASE WHEN t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type='' THEN 1 ELSE 0 END AS undated,ether_search_band(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS band,ether_search_rank(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS impact FROM (SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick FROM catalog_search_lexemes n WHERE n.key=NEW.key AND n.field<4 AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=n.key LIMIT 1 OFFSET 0)) named WHERE pick=1) distinct_names WHERE ordinal<=24) n JOIN catalog_titles t ON t.key=n.key CROSS JOIN LATERAL ether_lexeme_terms(n.words,false) AS term GROUP BY (term.gram COLLATE "C"),n.key,t.type,t.year,t.released_ts,t.release_epoch,t.manual_type,t.popularity,t.vote_count) next_postings);
INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band,impact) SELECT (term.gram COLLATE "C") AS gram,n.key AS key,MIN(term.tier) AS tier,t.type AS kind,t.year AS year,CASE WHEN t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type='' THEN 1 ELSE 0 END AS undated,ether_search_band(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS band,ether_search_rank(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS impact FROM (SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick FROM catalog_search_lexemes n WHERE n.key=NEW.key AND n.field<4 AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=n.key LIMIT 1 OFFSET 0)) named WHERE pick=1) distinct_names WHERE ordinal<=24) n JOIN catalog_titles t ON t.key=n.key CROSS JOIN LATERAL ether_lexeme_terms(n.words,false) AS term GROUP BY (term.gram COLLATE "C"),n.key,t.type,t.year,t.released_ts,t.release_epoch,t.manual_type,t.popularity,t.vote_count ORDER BY 1,2 ON CONFLICT(gram,key) DO UPDATE SET tier=excluded.tier,kind=excluded.kind,year=excluded.year,undated=excluded.undated,band=excluded.band,impact=excluded.impact WHERE (catalog_search_postings.tier,catalog_search_postings.kind,catalog_search_postings.year,catalog_search_postings.undated,catalog_search_postings.band,catalog_search_postings.impact) IS DISTINCT FROM (excluded.tier,excluded.kind,excluded.year,excluded.undated,excluded.band,excluded.impact);

 END IF;
 RETURN NULL;
END $$;
CREATE TABLE catalog_search_franchise_members (
    key bigint NOT NULL,
    collection_id bigint NOT NULL
);
CREATE TABLE catalog_search_frequency (
    gram text NOT NULL COLLATE pg_catalog."C",
    documents bigint NOT NULL,
    movies bigint DEFAULT 0 NOT NULL,
    shows bigint DEFAULT 0 NOT NULL,
    seasons bigint DEFAULT 0 NOT NULL,
    episodes bigint DEFAULT 0 NOT NULL,
    undated_movies bigint DEFAULT 0 NOT NULL,
    undated_shows bigint DEFAULT 0 NOT NULL
);
CREATE TABLE catalog_search_frequency_delta (
    gram text NOT NULL COLLATE pg_catalog."C",
    documents bigint NOT NULL,
    movies bigint NOT NULL,
    shows bigint NOT NULL,
    seasons bigint NOT NULL,
    episodes bigint NOT NULL,
    undated_movies bigint NOT NULL,
    undated_shows bigint NOT NULL
);
CREATE TABLE catalog_search_frequency_fold (
    xid bigint NOT NULL
);
CREATE TABLE catalog_search_lexemes (
    id bigint NOT NULL,
    key bigint NOT NULL,
    field integer NOT NULL,
    name text NOT NULL COLLATE pg_catalog."C",
    words text NOT NULL COLLATE pg_catalog."C"
);
CREATE TABLE catalog_search_lexicon_progress (
    id integer NOT NULL,
    last_key bigint NOT NULL,
    pending integer NOT NULL,
    CONSTRAINT catalog_search_lexicon_progress_id_check CHECK ((id = 1))
);
CREATE TABLE catalog_search_postings (
    gram text NOT NULL COLLATE pg_catalog."C",
    key bigint NOT NULL,
    tier integer NOT NULL,
    kind text NOT NULL,
    year integer NOT NULL,
    undated integer NOT NULL,
    band integer NOT NULL,
    impact integer DEFAULT 0 NOT NULL
);
CREATE TABLE catalog_search_spellings (
    signature text NOT NULL COLLATE pg_catalog."C",
    word text NOT NULL COLLATE pg_catalog."C"
);
ALTER TABLE catalog_search_lexemes ALTER COLUMN id ADD GENERATED BY DEFAULT AS IDENTITY (
    SEQUENCE NAME catalog_search_lexemes_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);
ALTER TABLE ONLY catalog_search_franchise_members
    ADD CONSTRAINT catalog_search_franchise_members_pkey PRIMARY KEY (key);
ALTER TABLE ONLY catalog_search_frequency_fold
    ADD CONSTRAINT catalog_search_frequency_fold_pkey PRIMARY KEY (xid);
ALTER TABLE ONLY catalog_search_frequency
    ADD CONSTRAINT catalog_search_frequency_pkey PRIMARY KEY (gram);
ALTER TABLE ONLY catalog_search_lexemes
    ADD CONSTRAINT catalog_search_lexemes_key_field_name_key UNIQUE (key, field, name);
ALTER TABLE ONLY catalog_search_lexemes
    ADD CONSTRAINT catalog_search_lexemes_pkey PRIMARY KEY (id);
ALTER TABLE ONLY catalog_search_lexicon_progress
    ADD CONSTRAINT catalog_search_lexicon_progress_pkey PRIMARY KEY (id);
ALTER TABLE ONLY catalog_search_postings
    ADD CONSTRAINT catalog_search_postings_pkey PRIMARY KEY (gram, key);
ALTER TABLE ONLY catalog_search_spellings
    ADD CONSTRAINT catalog_search_spellings_pkey PRIMARY KEY (signature, word);
CREATE INDEX catalog_search_franchise_members_lookup ON catalog_search_franchise_members USING btree (collection_id, key);
CREATE INDEX catalog_search_frequency_delta_gram ON catalog_search_frequency_delta USING btree (gram);
CREATE INDEX catalog_search_postings_key ON catalog_search_postings USING btree (key, gram, tier);
CREATE INDEX catalog_search_postings_rank ON catalog_search_postings USING btree (gram, tier, impact DESC, key, kind, year);
CREATE TRIGGER catalog_search_alias AFTER INSERT OR DELETE OR UPDATE OF old_key ON catalog_identity_alias FOR EACH ROW EXECUTE FUNCTION ether_sync_search_alias();
CREATE TRIGGER catalog_search_franchise_member AFTER INSERT OR DELETE OR UPDATE OF key, type, adult, collection_id ON catalog_titles FOR EACH ROW EXECUTE FUNCTION ether_sync_search_franchise_member();
CREATE TRIGGER catalog_search_posting_title_impact AFTER UPDATE OF popularity, vote_count, year, released_ts, release_epoch, manual_type ON catalog_titles FOR EACH ROW WHEN (((old.year <> new.year) OR (
        CASE
            WHEN ((old.released_ts = 0) AND (old.release_epoch <> 1) AND (old.manual_type = ''::text)) THEN 1
            ELSE 0
        END <>
        CASE
            WHEN ((new.released_ts = 0) AND (new.release_epoch <> 1) AND (new.manual_type = ''::text)) THEN 1
            ELSE 0
        END) OR (ether_search_rank(old.popularity, old.vote_count) <> ether_search_rank(new.popularity, new.vote_count)))) EXECUTE FUNCTION ether_refresh_search_impact();
CREATE TRIGGER catalog_search_postings_frequency_delete AFTER DELETE ON catalog_search_postings REFERENCING OLD TABLE AS ether_removed_postings FOR EACH STATEMENT EXECUTE FUNCTION ether_sync_stored_posting_frequency_delete();
CREATE TRIGGER catalog_search_postings_frequency_insert AFTER INSERT ON catalog_search_postings REFERENCING NEW TABLE AS ether_added_postings FOR EACH STATEMENT EXECUTE FUNCTION ether_sync_stored_posting_frequency_insert();
CREATE TRIGGER catalog_search_postings_frequency_update AFTER UPDATE ON catalog_search_postings REFERENCING OLD TABLE AS ether_old_postings NEW TABLE AS ether_new_postings FOR EACH STATEMENT EXECUTE FUNCTION ether_sync_stored_posting_frequency_update();
CREATE TRIGGER catalog_stored_lexicon_alternate AFTER INSERT OR DELETE OR UPDATE OF key, title ON catalog_alt_titles FOR EACH ROW EXECUTE FUNCTION ether_sync_stored_alternate_lexeme();
CREATE TRIGGER catalog_stored_lexicon_franchise AFTER INSERT OR DELETE OR UPDATE OF collection_id, name, member_count ON catalog_franchises FOR EACH ROW EXECUTE FUNCTION ether_sync_stored_franchise_lexeme();
CREATE TRIGGER catalog_stored_lexicon_title AFTER INSERT OR DELETE OR UPDATE OF key, type, adult, title, original_title, english_title, collection_name ON catalog_titles FOR EACH ROW EXECUTE FUNCTION ether_sync_stored_title_lexemes();
