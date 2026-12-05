package migrations

import (
	"github.com/pocketbase/pocketbase/core"
)

// Installs a SQLite-compatible strftime(fmt, time) for the filter `strftime()` macro and
// for raw SQL ported from SQLite. Supported specifiers: %Y %m %d %H %M %S %f %j %w %s %%.
func init() {
	core.SystemMigrations.Add(&core.Migration{
		Up: func(txApp core.App) error {
			_, err := txApp.DB().NewQuery(`
	CREATE OR REPLACE FUNCTION strftime(fmt text, ts timestamp) RETURNS text AS $$
	DECLARE
		res text := '';
		i int := 1;
		c text;
	BEGIN
		IF fmt IS NULL OR ts IS NULL THEN RETURN NULL; END IF;
		WHILE i <= length(fmt) LOOP
			c := substr(fmt, i, 1);
			IF c = '%' AND i < length(fmt) THEN
				i := i + 1;
				c := substr(fmt, i, 1);
				res := res || CASE c
					WHEN 'Y' THEN to_char(ts, 'YYYY')
					WHEN 'm' THEN to_char(ts, 'MM')
					WHEN 'd' THEN to_char(ts, 'DD')
					WHEN 'H' THEN to_char(ts, 'HH24')
					WHEN 'M' THEN to_char(ts, 'MI')
					WHEN 'S' THEN to_char(ts, 'SS')
					WHEN 'f' THEN to_char(ts, 'SS.MS')
					WHEN 'j' THEN to_char(ts, 'DDD')
					WHEN 'w' THEN extract(dow FROM ts)::int::text
					WHEN 's' THEN floor(extract(epoch FROM ts))::bigint::text
					WHEN '%' THEN '%'
					ELSE '%' || c
				END;
			ELSE
				res := res || c;
			END IF;
			i := i + 1;
		END LOOP;
		RETURN res;
	END;
	$$ LANGUAGE plpgsql IMMUTABLE;

	-- SQLite json_extract returns SQL NULL for a JSON null; mirror that (PG jsonb 'null' is not SQL NULL).
	CREATE OR REPLACE FUNCTION json_query_or_null(p_input jsonb, p_query text) RETURNS jsonb AS $$
		SELECT NULLIF(JSON_QUERY(p_input, p_query), 'null'::jsonb)
	$$ LANGUAGE sql IMMUTABLE;

	CREATE OR REPLACE FUNCTION json_query_or_null(p_input anyelement, p_query text) RETURNS jsonb AS $$
	BEGIN
		RETURN NULLIF(JSON_QUERY(p_input::text::jsonb, p_query), 'null'::jsonb);
	EXCEPTION WHEN others THEN
		RETURN NULL;
	END;
	$$ LANGUAGE plpgsql STABLE;

	CREATE OR REPLACE FUNCTION strftime(fmt text, ts text) RETURNS text AS $$
		SELECT strftime(fmt, CASE WHEN lower(ts) = 'now' THEN (now() AT TIME ZONE 'UTC') ELSE ts::timestamp END)
	$$ LANGUAGE sql STABLE;
			`).Execute()
			return err
		},
		Down: func(txApp core.App) error { return nil },
	})
}
