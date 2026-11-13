-- A raw IANA zone or a client's currency list can single out an install. Ingest keeps only the
-- zone's country now; this removes what it stored before that.
update events set props = props - 'time_zone' - 'currencies'
  where name = 'app.location' and (props ? 'time_zone' or props ? 'currencies');

-- Same output as 0002; naming the columns drops the `o.*` dependency on the two going away.
create or replace view v_install_home as
with obs as (
  select o.install_id, o.tz_country, o.storefront, o.region, o.base_currency, o.app_language,
    i.app_id, i.user_id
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

alter table location_observations drop column time_zone, drop column currencies;
