ALTER TABLE public.browser_agent_settings
    ADD COLUMN IF NOT EXISTS environments jsonb NOT NULL DEFAULT '{}'::jsonb;
