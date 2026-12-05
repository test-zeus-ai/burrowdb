ALTER TABLE _logs ALTER COLUMN id DROP DEFAULT;
ALTER TABLE _logs ALTER COLUMN id TYPE text USING id::text;
ALTER TABLE _logs ALTER COLUMN id SET DEFAULT ('r'||lower(hex(randomblob(7))));
