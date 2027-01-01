-- Run in the record writer's transaction, with the runtime schema first on
-- search_path. This is also the upgrade for an existing runtime record.
DO $install$
DECLARE
    schema_name text := current_schema();
    layout_doc jsonb;
    source_row record;
    sources text := '';
BEGIN
    SELECT layout::jsonb INTO STRICT layout_doc FROM superschematic_runtime;
    FOR source_row IN
        SELECT t.value->'events'->>'table' AS name, t.value->'events'->>'at' AS at_column
        FROM jsonb_each(layout_doc->'types') t
        WHERE t.value->'events'->>'table' IS NOT NULL
        UNION
        SELECT (parse_ident(layout_doc->'features'->'queues'->c.value->>'table'))[1], NULL
        FROM jsonb_each_text(layout_doc->'features'->'cleared') c
        ORDER BY 1
    LOOP
        IF source_row.name IS NULL THEN CONTINUE; END IF;
        IF EXISTS (
            SELECT FROM pg_trigger t
            JOIN pg_class r ON r.oid = t.tgrelid
            WHERE r.relnamespace = schema_name::regnamespace
                AND r.relname = source_row.name AND t.tgname = 'superschematic_index_event'
        ) THEN CONTINUE; END IF;

        IF sources = '' THEN
            CREATE TABLE IF NOT EXISTS superschematic_event_log (
                seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
                source text NOT NULL, message uuid NOT NULL, UNIQUE (message, source)
            );
            CREATE OR REPLACE FUNCTION superschematic_index_event() RETURNS trigger
            LANGUAGE plpgsql AS $trigger$
            BEGIN
                IF TG_OP = 'DELETE' THEN
                    EXECUTE format('DELETE FROM %I.superschematic_event_log WHERE source = $1 AND message = $2', TG_TABLE_SCHEMA)
                        USING TG_TABLE_NAME::text, OLD.id;
                ELSE
                    -- A sequence alone permits a later number to commit first.
                    -- Include writers outside the runtime's own request lock.
                    PERFORM pg_advisory_xact_lock(hashtext('superschematic_events:' || TG_TABLE_SCHEMA));
                    EXECUTE format('INSERT INTO %I.superschematic_event_log (source, message) VALUES ($1, $2)', TG_TABLE_SCHEMA)
                        USING TG_TABLE_NAME::text, NEW.id;
                END IF;
                RETURN NULL;
            END
            $trigger$;
        ELSE
            sources := sources || ' UNION ALL ';
        END IF;
        EXECUTE format('CREATE TRIGGER superschematic_index_event AFTER INSERT OR DELETE ON %I.%I
            FOR EACH ROW EXECUTE FUNCTION %I.superschematic_index_event()', schema_name, source_row.name, schema_name);

        sources := sources || format('SELECT %L AS source, id AS message, %s AS emitted,
            floor(extract(epoch FROM created_at) * 1000)::bigint AS written FROM %I.%I',
            source_row.name, COALESCE(quote_ident(source_row.at_column), 'NULL::bigint'), schema_name, source_row.name);
    END LOOP;
    IF sources <> '' THEN
        -- Reproduce the old order once. A clear follows the last event
        -- written by its database timestamp, regardless of clock skew.
        EXECUTE 'WITH ranked AS (
            SELECT *, CASE WHEN emitted IS NOT NULL THEN row_number() OVER
                (ORDER BY emitted NULLS LAST, written, source, message) END AS pos FROM (' || sources || ') q
        ), placed AS (
            SELECT *, COALESCE(pos, max(pos) OVER (ORDER BY written), 0) AS slot FROM ranked
        )
        INSERT INTO superschematic_event_log (source, message)
        SELECT source, message FROM placed ORDER BY slot, pos NULLS LAST, written, source, message
        ON CONFLICT (source, message) DO NOTHING';
    END IF;
END
$install$;
