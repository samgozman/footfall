create view v_sessions as
select
  app_id,
  install_id,
  session_id,
  min(ts) as started_at,
  max(ts) as ended_at,
  max(ts) - min(ts) as duration,
  count(*) as events,
  (array_agg(props ->> 'entry' order by seq) filter (where name = 'session.start'))[1] as entry_point,
  (array_agg(screen order by seq desc) filter (where screen is not null and name <> 'session.end'))[1] as exit_screen,
  bool_and(attested) as attested
from events
where session_id is not null
group by app_id, install_id, session_id;

create view v_flows as
select
  app_id,
  install_id,
  session_id,
  flow_id,
  max(parent_flow_id) as parent_flow_id,
  regexp_replace((array_agg(name order by ts, seq))[1], '\.[^.]+$', '') as flow,
  min(ts) as started_at,
  max(ts) as ended_at,
  max(ts) - min(ts) as duration,
  case
    when bool_or(name like '%.completed') then 'completed'
    when bool_or(name like '%.abandoned' or name like '%.cancelled') then 'abandoned'
    else 'open'
  end as status
from events
where flow_id is not null
group by app_id, install_id, session_id, flow_id;

create view v_dau as
select
  app_id,
  (ts at time zone 'UTC')::date as day,
  count(distinct install_id) as installs,
  count(distinct coalesce(user_id, install_id)) as users,
  count(distinct install_id) filter (where attested) as attested_installs,
  count(distinct coalesce(user_id, install_id)) filter (where attested) as attested_users
from events
group by 1, 2;

create view v_wau as
select
  app_id,
  date_trunc('week', ts at time zone 'UTC')::date as week,
  count(distinct install_id) as installs,
  count(distinct coalesce(user_id, install_id)) as users,
  count(distinct install_id) filter (where attested) as attested_installs,
  count(distinct coalesce(user_id, install_id)) filter (where attested) as attested_users
from events
group by 1, 2;

create view v_mau as
select
  app_id,
  date_trunc('month', ts at time zone 'UTC')::date as month,
  count(distinct install_id) as installs,
  count(distinct coalesce(user_id, install_id)) as users,
  count(distinct install_id) filter (where attested) as attested_installs,
  count(distinct coalesce(user_id, install_id)) filter (where attested) as attested_users
from events
group by 1, 2;

create view v_new_installs as
select
  app_id,
  (first_seen at time zone 'UTC')::date as day,
  count(*) as installs,
  count(*) filter (where attested) as attested_installs
from installs
where not re_consent
group by 1, 2;

create view v_retention_weekly as
with cohort as (
  select id as install_id, app_id, date_trunc('week', first_seen at time zone 'UTC')::date as cohort_week
  from installs
  where not re_consent
),
activity as (
  select distinct install_id, date_trunc('week', ts at time zone 'UTC')::date as week
  from events
  where install_id is not null
),
sizes as (
  select app_id, cohort_week, count(*) as cohort_size from cohort group by 1, 2
)
select
  c.app_id,
  c.cohort_week,
  (a.week - c.cohort_week) / 7 as week_n,
  s.cohort_size,
  count(distinct c.install_id) as active_installs,
  round(count(distinct c.install_id)::numeric / s.cohort_size, 4) as retention
from cohort c
join activity a on a.install_id = c.install_id and a.week >= c.cohort_week
join sizes s on s.app_id = c.app_id and s.cohort_week = c.cohort_week
group by c.app_id, c.cohort_week, week_n, s.cohort_size;

create view v_install_home as
with obs as (
  select o.*, i.app_id, i.user_id
  from location_observations o
  join installs i on i.id = o.install_id
  where o.day >= current_date - 90
),
tz as (
  select
    install_id,
    tz_country,
    count(*) as days,
    row_number() over (partition by install_id order by count(*) desc, tz_country) as rn
  from obs
  where tz_country is not null
  group by install_id, tz_country
),
totals as (
  select
    install_id,
    app_id,
    max(user_id) as user_id,
    count(*) as days,
    mode() within group (order by storefront) as storefront,
    mode() within group (order by region) as region,
    mode() within group (order by base_currency) as base_currency,
    mode() within group (order by app_language) as language
  from obs
  group by install_id, app_id
)
select
  t.install_id,
  t.app_id,
  t.user_id,
  h.tz_country as home_country,
  round(coalesce(h.days, 0)::numeric / t.days, 3) as home_certainty,
  t.storefront = h.tz_country as storefront_match,
  t.region = h.tz_country as region_match,
  t.base_currency = g.currency as currency_match,
  t.language,
  case
    when h.tz_country is null then 'unknown'
    when h.days::numeric / t.days < 0.6 then 'traveler'
    when t.storefront is not null and t.storefront <> h.tz_country then 'foreign_store'
    when t.base_currency is not null and t.base_currency is distinct from g.currency then 'multi_currency'
    else 'aligned'
  end as segment
from totals t
left join tz h on h.install_id = t.install_id and h.rn = 1
left join geo_countries g on g.alpha2 = h.tz_country;

create view v_user_home as
select
  app_id,
  coalesce(user_id, install_id) as user_key,
  count(*) as installs,
  mode() within group (order by home_country) as home_country,
  max(home_certainty) as home_certainty,
  (array_agg(segment order by home_certainty desc))[1] as segment,
  mode() within group (order by language) as language
from v_install_home
group by 1, 2;

create view v_home_country_counts as
select app_id, home_country, count(*) as installs
from v_install_home
where home_country is not null
group by 1, 2;

-- Same rule as geo.Generalize: the country when common enough, else its macro-region.
create view v_install_area as
select
  h.install_id,
  h.app_id,
  case
    when h.home_country is null then 'unknown'
    when c.installs >= (select value::int from settings where key = 'anon_country_min_installs') then h.home_country
    else coalesce(g.area, 'other')
  end as area
from v_install_home h
left join v_home_country_counts c on c.app_id = h.app_id and c.home_country = h.home_country
left join geo_countries g on g.alpha2 = h.home_country;

create view v_consent_rate as
select
  app_id,
  date_trunc('week', day)::date as week,
  platform,
  sum(count) filter (where decision = 'accepted') as accepted,
  sum(count) filter (where decision = 'declined') as declined,
  round(coalesce(sum(count) filter (where decision = 'accepted'), 0)::numeric / nullif(sum(count), 0), 4) as opt_in_rate
from consent_daily
group by 1, 2, 3;

create view v_country_breakdown_safe as
with counts as (
  select app_id, home_country, count(*) as installs
  from v_install_home
  where home_country is not null
  group by 1, 2
),
k as (
  select value::int as k from settings where key = 'display_k'
)
select
  app_id,
  case when installs >= k.k then home_country else 'other' end as country,
  sum(installs)::int as installs
from counts cross join k
group by 1, 2;

create view v_events_by_area as
select
  e.app_id,
  (e.ts at time zone 'UTC')::date as day,
  e.name,
  coalesce(e.home_area, a.area, 'unknown') as area,
  count(*) as events
from events e
left join v_install_area a on a.install_id = e.install_id
group by 1, 2, 3, 4;
