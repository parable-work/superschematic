== d8cf496af, Postgres|created_by|folder|folder_id
CREATE OR REPLACE FUNCTION document_audience() RETURNS trigger AS $$
DECLARE
  parent_audience UUID[];
  parent_agents TEXT;
  has_parent BOOLEAN := FALSE;
  own UUID[];
BEGIN
  -- The @audience of Document (D156): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  IF NEW.audience IS NULL OR NEW.audience NOT IN ('everyone', 'private', 'named', 'inherit') THEN
    RAISE EXCEPTION 'document.audience is none of everyone, private, named, inherit: %', NEW.audience
      USING ERRCODE = 'check_violation', CONSTRAINT = 'document_audience';
  END IF;
  IF NEW.agent_access IS NULL OR NEW.agent_access NOT IN ('followRole', 'readOnly', 'none') THEN
    RAISE EXCEPTION 'document.agent_access is none of followRole, readOnly, none: %', NEW.agent_access
      USING ERRCODE = 'check_violation', CONSTRAINT = 'document_audience';
  END IF;
  own := array_remove(ARRAY[NEW.created_by]::UUID[], NULL);
  IF NEW.audience = 'inherit' AND NEW.folder_id IS NOT NULL THEN
    SELECT p.effective_audience, p.effective_agents INTO parent_audience, parent_agents
      FROM folder p WHERE p.id = NEW.folder_id;
    has_parent := FOUND;
  END IF;
  NEW.effective_audience := CASE NEW.audience
    WHEN 'everyone' THEN NULL
    WHEN 'private' THEN own
    WHEN 'named' THEN own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL)
    -- inherit: the parent's, or the owner's alone with no parent.
    ELSE CASE WHEN has_parent THEN parent_audience ELSE own END
  END;
  NEW.effective_agents := NEW.agent_access;
  -- An inherited agent access is the least open of the two.
  IF has_parent AND array_position(ARRAY['followRole', 'readOnly', 'none'], parent_agents) > array_position(ARRAY['followRole', 'readOnly', 'none'], NEW.agent_access) THEN
    NEW.effective_agents := parent_agents;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql
== d8cf496af, Postgres|"owner"||
CREATE OR REPLACE FUNCTION folder_audience() RETURNS trigger AS $$
DECLARE
  parent_audience UUID[];
  parent_agents TEXT;
  has_parent BOOLEAN := FALSE;
  own UUID[];
BEGIN
  -- The @audience of Folder (D156): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  IF NEW.audience IS NULL OR NEW.audience NOT IN ('everyone', 'private', 'named') THEN
    RAISE EXCEPTION 'folder.audience is none of everyone, private, named: %', NEW.audience
      USING ERRCODE = 'check_violation', CONSTRAINT = 'folder_audience';
  END IF;
  IF NEW.agent_access IS NULL OR NEW.agent_access NOT IN ('followRole', 'readOnly', 'none') THEN
    RAISE EXCEPTION 'folder.agent_access is none of followRole, readOnly, none: %', NEW.agent_access
      USING ERRCODE = 'check_violation', CONSTRAINT = 'folder_audience';
  END IF;
  own := array_remove(ARRAY[NEW."owner"]::UUID[], NULL);
  NEW.effective_audience := CASE NEW.audience
    WHEN 'everyone' THEN NULL
    WHEN 'private' THEN own
    WHEN 'named' THEN own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL)
    -- inherit: the parent's, or the owner's alone with no parent.
    ELSE CASE WHEN has_parent THEN parent_audience ELSE own END
  END;
  NEW.effective_agents := NEW.agent_access;
  -- An inherited agent access is the least open of the two.
  IF has_parent AND array_position(ARRAY['followRole', 'readOnly', 'none'], parent_agents) > array_position(ARRAY['followRole', 'readOnly', 'none'], NEW.agent_access) THEN
    NEW.effective_agents := parent_agents;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql
== a88dddc80, SQLite|created_by|folder|folder_id
CREATE TRIGGER "trg_document_audience_update" AFTER UPDATE ON "document" FOR EACH ROW
WHEN NEW."audience" IS NULL OR NEW."audience" NOT IN ('everyone', 'private', 'named', 'inherit')
  OR NEW."agent_access" IS NULL OR NEW."agent_access" NOT IN ('followRole', 'readOnly', 'none')
  OR NEW."effective_audience" IS NOT CASE NEW."audience" WHEN 'everyone' THEN NULL WHEN 'private' THEN CASE WHEN NEW."created_by" IS NULL THEN '[]' ELSE json_array(NEW."created_by") END WHEN 'named' THEN (SELECT json_group_array(audience_member.value) FROM (SELECT NEW."created_by" AS value WHERE NEW."created_by" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE(NEW."audience_named", '[]')) WHERE value IS NOT NULL) AS audience_member) ELSE CASE WHEN NEW."folder_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."folder_id") THEN (SELECT audience_parent."effective_audience" FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."folder_id") ELSE CASE WHEN NEW."created_by" IS NULL THEN '[]' ELSE json_array(NEW."created_by") END END END
  OR NEW."effective_agents" IS NOT CASE WHEN NEW."audience" = 'inherit' AND NEW."folder_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."folder_id") AND CASE (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."folder_id") WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END > CASE NEW."agent_access" WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END THEN (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."folder_id") ELSE NEW."agent_access" END
BEGIN
  -- The @audience of Document (D156, D182): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  SELECT RAISE(ABORT, 'document.audience is none of everyone, private, named, inherit') WHERE NEW."audience" IS NULL OR NEW."audience" NOT IN ('everyone', 'private', 'named', 'inherit');
  SELECT RAISE(ABORT, 'document.agent_access is none of followRole, readOnly, none') WHERE NEW."agent_access" IS NULL OR NEW."agent_access" NOT IN ('followRole', 'readOnly', 'none');
  UPDATE "document" SET "effective_audience" = CASE "document"."audience" WHEN 'everyone' THEN NULL WHEN 'private' THEN CASE WHEN "document"."created_by" IS NULL THEN '[]' ELSE json_array("document"."created_by") END WHEN 'named' THEN (SELECT json_group_array(audience_member.value) FROM (SELECT "document"."created_by" AS value WHERE "document"."created_by" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE("document"."audience_named", '[]')) WHERE value IS NOT NULL) AS audience_member) ELSE CASE WHEN "document"."folder_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = "document"."folder_id") THEN (SELECT audience_parent."effective_audience" FROM "folder" AS audience_parent WHERE audience_parent."id" = "document"."folder_id") ELSE CASE WHEN "document"."created_by" IS NULL THEN '[]' ELSE json_array("document"."created_by") END END END,
    "effective_agents" = CASE WHEN "document"."audience" = 'inherit' AND "document"."folder_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = "document"."folder_id") AND CASE (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."id" = "document"."folder_id") WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END > CASE "document"."agent_access" WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END THEN (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."id" = "document"."folder_id") ELSE "document"."agent_access" END
    WHERE "document"."id" = NEW."id";
END
== a88dddc80, SQLite|"owner"||
CREATE TRIGGER "trg_folder_audience_update" AFTER UPDATE ON "folder" FOR EACH ROW
WHEN NEW."audience" IS NULL OR NEW."audience" NOT IN ('everyone', 'private', 'named')
  OR NEW."agent_access" IS NULL OR NEW."agent_access" NOT IN ('followRole', 'readOnly', 'none')
  OR NEW."effective_audience" IS NOT CASE NEW."audience" WHEN 'everyone' THEN NULL WHEN 'private' THEN CASE WHEN NEW."owner" IS NULL THEN '[]' ELSE json_array(NEW."owner") END WHEN 'named' THEN (SELECT json_group_array(audience_member.value) FROM (SELECT NEW."owner" AS value WHERE NEW."owner" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE(NEW."audience_named", '[]')) WHERE value IS NOT NULL) AS audience_member) ELSE CASE WHEN NEW."owner" IS NULL THEN '[]' ELSE json_array(NEW."owner") END END
  OR NEW."effective_agents" IS NOT NEW."agent_access"
BEGIN
  -- The @audience of Folder (D156, D182): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  SELECT RAISE(ABORT, 'folder.audience is none of everyone, private, named') WHERE NEW."audience" IS NULL OR NEW."audience" NOT IN ('everyone', 'private', 'named');
  SELECT RAISE(ABORT, 'folder.agent_access is none of followRole, readOnly, none') WHERE NEW."agent_access" IS NULL OR NEW."agent_access" NOT IN ('followRole', 'readOnly', 'none');
  UPDATE "folder" SET "effective_audience" = CASE "folder"."audience" WHEN 'everyone' THEN NULL WHEN 'private' THEN CASE WHEN "folder"."owner" IS NULL THEN '[]' ELSE json_array("folder"."owner") END WHEN 'named' THEN (SELECT json_group_array(audience_member.value) FROM (SELECT "folder"."owner" AS value WHERE "folder"."owner" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE("folder"."audience_named", '[]')) WHERE value IS NOT NULL) AS audience_member) ELSE CASE WHEN "folder"."owner" IS NULL THEN '[]' ELSE json_array("folder"."owner") END END,
    "effective_agents" = "folder"."agent_access"
    WHERE "folder"."id" = NEW."id";
END
== 511e52ed6 with tenants, Postgres|created_by|folder|folder_id
CREATE OR REPLACE FUNCTION document_audience() RETURNS trigger AS $$
DECLARE
  parent_audience UUID[];
  parent_agents TEXT;
  has_parent BOOLEAN := FALSE;
  own UUID[];
BEGIN
  -- The @audience of Document (D156): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  IF NEW.audience IS NULL OR NEW.audience NOT IN ('everyone', 'private', 'named', 'inherit') THEN
    RAISE EXCEPTION 'document.audience is none of everyone, private, named, inherit: %', NEW.audience
      USING ERRCODE = 'check_violation', CONSTRAINT = 'document_audience';
  END IF;
  IF NEW.agent_access IS NULL OR NEW.agent_access NOT IN ('followRole', 'readOnly', 'none') THEN
    RAISE EXCEPTION 'document.agent_access is none of followRole, readOnly, none: %', NEW.agent_access
      USING ERRCODE = 'check_violation', CONSTRAINT = 'document_audience';
  END IF;
  own := array_remove(ARRAY[NEW.created_by]::UUID[], NULL);
  IF NEW.audience = 'inherit' AND NEW.folder_id IS NOT NULL THEN
    SELECT p.effective_audience, p.effective_agents INTO parent_audience, parent_agents
      FROM folder p WHERE p."tenant_id" = NEW."tenant_id" AND p.id = NEW.folder_id;
    has_parent := FOUND;
  END IF;
  NEW.effective_audience := CASE NEW.audience
    WHEN 'everyone' THEN NULL
    WHEN 'private' THEN own
    WHEN 'named' THEN own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL)
    -- inherit: the parent's, or the owner's alone with no parent.
    ELSE CASE WHEN has_parent THEN parent_audience ELSE own END
  END;
  NEW.effective_agents := NEW.agent_access;
  -- An inherited agent access is the least open of the two.
  IF has_parent AND array_position(ARRAY['followRole', 'readOnly', 'none'], parent_agents) > array_position(ARRAY['followRole', 'readOnly', 'none'], NEW.agent_access) THEN
    NEW.effective_agents := parent_agents;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql
== 511e52ed6 with tenants, SQLite|created_by|folder|folder_id
CREATE TRIGGER "trg_document_audience_update" AFTER UPDATE ON "document" FOR EACH ROW
WHEN NEW."audience" IS NULL OR NEW."audience" NOT IN ('everyone', 'private', 'named', 'inherit')
  OR NEW."agent_access" IS NULL OR NEW."agent_access" NOT IN ('followRole', 'readOnly', 'none')
  OR NEW."effective_audience" IS NOT CASE NEW."audience" WHEN 'everyone' THEN NULL WHEN 'private' THEN CASE WHEN NEW."created_by" IS NULL THEN '[]' ELSE json_array(NEW."created_by") END WHEN 'named' THEN (SELECT json_group_array(audience_member.value) FROM (SELECT NEW."created_by" AS value WHERE NEW."created_by" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE(NEW."audience_named", '[]')) WHERE value IS NOT NULL) AS audience_member) ELSE CASE WHEN NEW."folder_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."tenant_id" = NEW."tenant_id" AND audience_parent."id" = NEW."folder_id") THEN (SELECT audience_parent."effective_audience" FROM "folder" AS audience_parent WHERE audience_parent."tenant_id" = NEW."tenant_id" AND audience_parent."id" = NEW."folder_id") ELSE CASE WHEN NEW."created_by" IS NULL THEN '[]' ELSE json_array(NEW."created_by") END END END
  OR NEW."effective_agents" IS NOT CASE WHEN NEW."audience" = 'inherit' AND NEW."folder_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."tenant_id" = NEW."tenant_id" AND audience_parent."id" = NEW."folder_id") AND CASE (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."tenant_id" = NEW."tenant_id" AND audience_parent."id" = NEW."folder_id") WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END > CASE NEW."agent_access" WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END THEN (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."tenant_id" = NEW."tenant_id" AND audience_parent."id" = NEW."folder_id") ELSE NEW."agent_access" END
BEGIN
  -- The @audience of Document (D156, D182): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  SELECT RAISE(ABORT, 'document.audience is none of everyone, private, named, inherit') WHERE NEW."audience" IS NULL OR NEW."audience" NOT IN ('everyone', 'private', 'named', 'inherit');
  SELECT RAISE(ABORT, 'document.agent_access is none of followRole, readOnly, none') WHERE NEW."agent_access" IS NULL OR NEW."agent_access" NOT IN ('followRole', 'readOnly', 'none');
  UPDATE "document" SET "effective_audience" = CASE "document"."audience" WHEN 'everyone' THEN NULL WHEN 'private' THEN CASE WHEN "document"."created_by" IS NULL THEN '[]' ELSE json_array("document"."created_by") END WHEN 'named' THEN (SELECT json_group_array(audience_member.value) FROM (SELECT "document"."created_by" AS value WHERE "document"."created_by" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE("document"."audience_named", '[]')) WHERE value IS NOT NULL) AS audience_member) ELSE CASE WHEN "document"."folder_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."tenant_id" = "document"."tenant_id" AND audience_parent."id" = "document"."folder_id") THEN (SELECT audience_parent."effective_audience" FROM "folder" AS audience_parent WHERE audience_parent."tenant_id" = "document"."tenant_id" AND audience_parent."id" = "document"."folder_id") ELSE CASE WHEN "document"."created_by" IS NULL THEN '[]' ELSE json_array("document"."created_by") END END END,
    "effective_agents" = CASE WHEN "document"."audience" = 'inherit' AND "document"."folder_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."tenant_id" = "document"."tenant_id" AND audience_parent."id" = "document"."folder_id") AND CASE (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."tenant_id" = "document"."tenant_id" AND audience_parent."id" = "document"."folder_id") WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END > CASE "document"."agent_access" WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END THEN (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."tenant_id" = "document"."tenant_id" AND audience_parent."id" = "document"."folder_id") ELSE "document"."agent_access" END
    WHERE "document"."id" = NEW."id";
END
== 53a17d042, Postgres|created_by|folder|parent_id
CREATE OR REPLACE FUNCTION folder_audience() RETURNS trigger AS $$
DECLARE
  parent_audience UUID[];
  parent_comment UUID[];
  parent_edit UUID[];
  parent_agents TEXT;
  has_parent BOOLEAN := FALSE;
  own UUID[];
BEGIN
  -- The @audience of Folder (D156): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  IF NEW.audience IS NULL OR NEW.audience NOT IN ('everyone', 'private', 'named', 'inherit') THEN
    RAISE EXCEPTION 'folder.audience is none of everyone, private, named, inherit: %', NEW.audience
      USING ERRCODE = 'check_violation', CONSTRAINT = 'folder_audience';
  END IF;
  IF NEW.agent_access IS NULL OR NEW.agent_access NOT IN ('followRole', 'readOnly', 'none') THEN
    RAISE EXCEPTION 'folder.agent_access is none of followRole, readOnly, none: %', NEW.agent_access
      USING ERRCODE = 'check_violation', CONSTRAINT = 'folder_audience';
  END IF;
  IF NEW.audience_everyone IS NULL OR NEW.audience_everyone NOT IN ('read', 'comment', 'edit') THEN
    RAISE EXCEPTION 'folder.audience_everyone is none of read, comment, edit: %', NEW.audience_everyone
      USING ERRCODE = 'check_violation', CONSTRAINT = 'folder_audience';
  END IF;
  own := array_remove(ARRAY[NEW.created_by]::UUID[], NULL);
  IF NEW.audience = 'inherit' AND NEW.parent_id IS NOT NULL THEN
    SELECT p.effective_audience, p.effective_comment, p.effective_edit, p.effective_agents INTO parent_audience, parent_comment, parent_edit, parent_agents
      FROM folder p WHERE p.id = NEW.parent_id;
    has_parent := FOUND;
  END IF;
  NEW.effective_audience := CASE NEW.audience
    WHEN 'everyone' THEN NULL
    WHEN 'private' THEN own
    WHEN 'named' THEN own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    -- inherit: the parent's, or the owner's alone with no parent.
    ELSE CASE WHEN has_parent THEN parent_audience ELSE own END
  END;
  -- comment: whoever holds it, or a later level.
  NEW.effective_comment := CASE
    WHEN NEW.audience = 'everyone' AND NEW.audience_everyone IN ('comment', 'edit') THEN NULL
    WHEN NEW.audience IN ('everyone', 'named') THEN own || array_remove(COALESCE(NEW.audience_comment, '{}'::UUID[]), NULL) || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    WHEN NEW.audience = 'inherit' AND has_parent THEN parent_comment
    ELSE own
  END;
  -- edit: whoever holds it, or a later level.
  NEW.effective_edit := CASE
    WHEN NEW.audience = 'everyone' AND NEW.audience_everyone IN ('edit') THEN NULL
    WHEN NEW.audience IN ('everyone', 'named') THEN own || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)
    WHEN NEW.audience = 'inherit' AND has_parent THEN parent_edit
    ELSE own
  END;
  NEW.effective_agents := NEW.agent_access;
  -- An inherited agent access is the least open of the two.
  IF has_parent AND array_position(ARRAY['followRole', 'readOnly', 'none'], parent_agents) > array_position(ARRAY['followRole', 'readOnly', 'none'], NEW.agent_access) THEN
    NEW.effective_agents := parent_agents;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql
== 53a17d042, SQLite|created_by|folder|parent_id
CREATE TRIGGER "trg_folder_audience_update" AFTER UPDATE ON "folder" FOR EACH ROW
WHEN NEW."audience" IS NULL OR NEW."audience" NOT IN ('everyone', 'private', 'named', 'inherit')
  OR NEW."agent_access" IS NULL OR NEW."agent_access" NOT IN ('followRole', 'readOnly', 'none')
  OR NEW."audience_everyone" IS NULL OR NEW."audience_everyone" NOT IN ('read', 'comment', 'edit')
  OR NEW."effective_audience" IS NOT CASE NEW."audience" WHEN 'everyone' THEN NULL WHEN 'private' THEN CASE WHEN NEW."created_by" IS NULL THEN '[]' ELSE json_array(NEW."created_by") END WHEN 'named' THEN (SELECT json_group_array(audience_member.value) FROM (SELECT NEW."created_by" AS value WHERE NEW."created_by" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE(NEW."audience_named", '[]')) WHERE value IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE(NEW."audience_comment", '[]')) WHERE value IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE(NEW."audience_edit", '[]')) WHERE value IS NOT NULL) AS audience_member) ELSE CASE WHEN NEW."parent_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."parent_id") THEN (SELECT audience_parent."effective_audience" FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."parent_id") ELSE CASE WHEN NEW."created_by" IS NULL THEN '[]' ELSE json_array(NEW."created_by") END END END
  OR NEW."effective_comment" IS NOT CASE WHEN NEW."audience" = 'everyone' AND NEW."audience_everyone" IN ('comment', 'edit') THEN NULL WHEN NEW."audience" IN ('everyone', 'named') THEN (SELECT json_group_array(audience_member.value) FROM (SELECT NEW."created_by" AS value WHERE NEW."created_by" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE(NEW."audience_comment", '[]')) WHERE value IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE(NEW."audience_edit", '[]')) WHERE value IS NOT NULL) AS audience_member) WHEN NEW."audience" = 'inherit' AND NEW."parent_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."parent_id") THEN (SELECT audience_parent."effective_comment" FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."parent_id") ELSE CASE WHEN NEW."created_by" IS NULL THEN '[]' ELSE json_array(NEW."created_by") END END
  OR NEW."effective_edit" IS NOT CASE WHEN NEW."audience" = 'everyone' AND NEW."audience_everyone" IN ('edit') THEN NULL WHEN NEW."audience" IN ('everyone', 'named') THEN (SELECT json_group_array(audience_member.value) FROM (SELECT NEW."created_by" AS value WHERE NEW."created_by" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE(NEW."audience_edit", '[]')) WHERE value IS NOT NULL) AS audience_member) WHEN NEW."audience" = 'inherit' AND NEW."parent_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."parent_id") THEN (SELECT audience_parent."effective_edit" FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."parent_id") ELSE CASE WHEN NEW."created_by" IS NULL THEN '[]' ELSE json_array(NEW."created_by") END END
  OR NEW."effective_agents" IS NOT CASE WHEN NEW."audience" = 'inherit' AND NEW."parent_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."parent_id") AND CASE (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."parent_id") WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END > CASE NEW."agent_access" WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END THEN (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."id" = NEW."parent_id") ELSE NEW."agent_access" END
BEGIN
  -- The @audience of Folder (D156, D182): the row's audience resolved into
  -- effective_audience and effective_agents, whatever writes the row.
  SELECT RAISE(ABORT, 'folder.audience is none of everyone, private, named, inherit') WHERE NEW."audience" IS NULL OR NEW."audience" NOT IN ('everyone', 'private', 'named', 'inherit');
  SELECT RAISE(ABORT, 'folder.agent_access is none of followRole, readOnly, none') WHERE NEW."agent_access" IS NULL OR NEW."agent_access" NOT IN ('followRole', 'readOnly', 'none');
  SELECT RAISE(ABORT, 'folder.audience_everyone is none of read, comment, edit') WHERE NEW."audience_everyone" IS NULL OR NEW."audience_everyone" NOT IN ('read', 'comment', 'edit');
  UPDATE "folder" SET "effective_audience" = CASE "folder"."audience" WHEN 'everyone' THEN NULL WHEN 'private' THEN CASE WHEN "folder"."created_by" IS NULL THEN '[]' ELSE json_array("folder"."created_by") END WHEN 'named' THEN (SELECT json_group_array(audience_member.value) FROM (SELECT "folder"."created_by" AS value WHERE "folder"."created_by" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE("folder"."audience_named", '[]')) WHERE value IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE("folder"."audience_comment", '[]')) WHERE value IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE("folder"."audience_edit", '[]')) WHERE value IS NOT NULL) AS audience_member) ELSE CASE WHEN "folder"."parent_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = "folder"."parent_id") THEN (SELECT audience_parent."effective_audience" FROM "folder" AS audience_parent WHERE audience_parent."id" = "folder"."parent_id") ELSE CASE WHEN "folder"."created_by" IS NULL THEN '[]' ELSE json_array("folder"."created_by") END END END,
    "effective_comment" = CASE WHEN "folder"."audience" = 'everyone' AND "folder"."audience_everyone" IN ('comment', 'edit') THEN NULL WHEN "folder"."audience" IN ('everyone', 'named') THEN (SELECT json_group_array(audience_member.value) FROM (SELECT "folder"."created_by" AS value WHERE "folder"."created_by" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE("folder"."audience_comment", '[]')) WHERE value IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE("folder"."audience_edit", '[]')) WHERE value IS NOT NULL) AS audience_member) WHEN "folder"."audience" = 'inherit' AND "folder"."parent_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = "folder"."parent_id") THEN (SELECT audience_parent."effective_comment" FROM "folder" AS audience_parent WHERE audience_parent."id" = "folder"."parent_id") ELSE CASE WHEN "folder"."created_by" IS NULL THEN '[]' ELSE json_array("folder"."created_by") END END,
    "effective_edit" = CASE WHEN "folder"."audience" = 'everyone' AND "folder"."audience_everyone" IN ('edit') THEN NULL WHEN "folder"."audience" IN ('everyone', 'named') THEN (SELECT json_group_array(audience_member.value) FROM (SELECT "folder"."created_by" AS value WHERE "folder"."created_by" IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE("folder"."audience_edit", '[]')) WHERE value IS NOT NULL) AS audience_member) WHEN "folder"."audience" = 'inherit' AND "folder"."parent_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = "folder"."parent_id") THEN (SELECT audience_parent."effective_edit" FROM "folder" AS audience_parent WHERE audience_parent."id" = "folder"."parent_id") ELSE CASE WHEN "folder"."created_by" IS NULL THEN '[]' ELSE json_array("folder"."created_by") END END,
    "effective_agents" = CASE WHEN "folder"."audience" = 'inherit' AND "folder"."parent_id" IS NOT NULL AND EXISTS (SELECT 1 FROM "folder" AS audience_parent WHERE audience_parent."id" = "folder"."parent_id") AND CASE (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."id" = "folder"."parent_id") WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END > CASE "folder"."agent_access" WHEN 'followRole' THEN 0 WHEN 'readOnly' THEN 1 WHEN 'none' THEN 2 END THEN (SELECT audience_parent."effective_agents" FROM "folder" AS audience_parent WHERE audience_parent."id" = "folder"."parent_id") ELSE "folder"."agent_access" END
    WHERE "folder"."id" = NEW."id";
END
