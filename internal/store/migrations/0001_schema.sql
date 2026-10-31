create table apps (
  id text primary key,
  name text not null,
  team_id text not null,
  bundle_ids text[] not null,
  attest_envs text[] not null default '{}',
  allow_unattested bool not null default true,
  strict_events bool not null default false,
  enabled bool not null default true,
  min_app_version text,
  created_at timestamptz not null default now()
);

create table app_events (
  app_id text not null references apps on delete cascade,
  name text not null,
  primary key (app_id, name)
);

create table attest_challenges (
  challenge bytea primary key,
  app_id text not null references apps on delete cascade,
  expires_at timestamptz not null
);
create index attest_challenges_expires_at on attest_challenges (expires_at);

create table installs (
  id text primary key,
  app_id text not null references apps on delete cascade,
  attested bool not null,
  client_install_hash bytea unique,
  user_id text,
  first_seen timestamptz not null,
  last_seen timestamptz not null,
  first_app_version text,
  last_app_version text,
  platform text,
  re_consent bool not null default false,
  withdrawn_at timestamptz
);
create index installs_app_first_seen on installs (app_id, first_seen);
create index installs_last_seen on installs (last_seen);

create table attest_keys (
  key_id bytea primary key,
  install_id text not null unique references installs on delete cascade,
  rp_id text not null,
  public_key bytea not null,
  counter bigint not null,
  created_at timestamptz not null,
  last_used timestamptz
);

create table settings (
  key text primary key,
  value text not null
);
insert into settings (key, value) values ('display_k', '5'), ('anon_country_min_installs', '20');

create table pending_withdrawals (
  install_id text primary key,
  app_id text not null,
  requested_at timestamptz not null
);

create table ingest_batches (
  app_id text not null,
  install_id text not null,
  batch_id text not null,
  received_at timestamptz not null,
  primary key (app_id, install_id, batch_id)
);
create index ingest_batches_install on ingest_batches (install_id);

-- SHA-256 of identifiers of withdrawn installs, so a late or retrying client
-- keeps getting 410 instead of silently enrolling again. Not linked to any data.
create table withdrawn_identities (
  hash bytea primary key,
  created_at timestamptz not null
);
create index ingest_batches_received_at on ingest_batches (received_at);

create table events (
  received_at timestamptz not null,
  app_id text not null,
  install_id text,
  user_id text,
  event_id text not null,
  name text not null,
  ts timestamptz not null,
  ts_suspect bool not null default false,
  session_id text,
  seq int,
  screen text,
  parent_screen text,
  flow_id text,
  parent_flow_id text,
  app_version text,
  platform text,
  device_class text,
  os_version text,
  attested bool not null,
  home_area text,
  props jsonb not null default '{}'
) partition by range (received_at);
create index events_app_ts on events (app_id, ts);
create index events_app_name_ts on events (app_id, name, ts);
create index events_install_session_seq on events (install_id, session_id, seq);

create table install_profile (
  install_id text primary key references installs on delete cascade,
  updated_at timestamptz not null,
  props jsonb not null
);

create table location_observations (
  install_id text not null references installs on delete cascade,
  day date not null,
  storefront text,
  region text,
  time_zone text,
  tz_country text,
  device_language text,
  app_language text,
  base_currency text,
  locale_currency text,
  currencies text[],
  primary key (install_id, day)
);

create table consent_daily (
  app_id text not null references apps on delete cascade,
  day date not null,
  decision text not null check (decision in ('accepted', 'declined')),
  app_version text not null,
  platform text not null,
  count int not null,
  primary key (app_id, day, decision, app_version, platform)
);

create table daily_active (
  app_id text not null,
  day date not null,
  platform text not null,
  app_version text not null,
  installs int not null,
  attested_installs int not null,
  primary key (app_id, day, platform, app_version)
);

create table daily_event_counts (
  app_id text not null,
  day date not null,
  name text not null,
  events int not null,
  installs int not null,
  primary key (app_id, day, name)
);

-- Filled from internal/geo on every migrate run.
create table geo_countries (
  alpha2 text primary key,
  alpha3 text not null,
  currency text,
  area text not null
);

create table job_runs (
  name text primary key,
  last_run timestamptz not null
);
