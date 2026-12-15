-- Only explicitly opted-in previews may use disposable engine storage.
-- Existing rows read false without rewriting any project settings.
CREATE OR REPLACE FUNCTION preview_settings(p projects) RETURNS json LANGUAGE sql STABLE AS $$
  SELECT json_build_object('image', p.preview_settings->'image',
    'imageId', p.preview_image_id,
    'egress', COALESCE(p.preview_settings->'egress', '[]'::jsonb),
    'idleTimeoutMinutes', COALESCE((p.preview_settings->>'idleTimeoutMinutes')::float8, 15),
    'firstWakeTimeoutMinutes', COALESCE((p.preview_settings->>'firstWakeTimeoutMinutes')::int, 15),
    'wakeTimeoutMinutes', COALESCE((p.preview_settings->>'wakeTimeoutMinutes')::int, 5),
    'machineSize', p.preview_settings->'machineSize',
    'disposableEngineStore', COALESCE(p.preview_settings->'disposableEngineStore' = 'true'::jsonb, false))
$$;
