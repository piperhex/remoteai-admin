CREATE TABLE IF NOT EXISTS public.browser_agent_settings (
    id text PRIMARY KEY,
    revision bigint NOT NULL DEFAULT 0,
    profiles jsonb NOT NULL DEFAULT '[]'::jsonb
);
INSERT INTO public.browser_agent_settings (id) VALUES ('current') ON CONFLICT (id) DO NOTHING;
