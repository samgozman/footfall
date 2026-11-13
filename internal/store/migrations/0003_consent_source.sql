-- Where a decision was made (onboarding, a settings toggle, ...), and withdrawals counted
-- as their own decision, still as daily aggregates with no install attached.
alter table consent_daily add column source text not null default 'unknown';
alter table consent_daily drop constraint consent_daily_pkey;
alter table consent_daily add primary key (app_id, day, decision, source, app_version, platform);
alter table consent_daily drop constraint consent_daily_decision_check;
alter table consent_daily add constraint consent_daily_decision_check
  check (decision in ('accepted', 'declined', 'withdrawn'));

-- Same columns as before plus withdrawn; opt_in_rate still ignores withdrawals.
create or replace view v_consent_rate as
select
  app_id,
  date_trunc('week', day)::date as week,
  platform,
  sum(count) filter (where decision = 'accepted') as accepted,
  sum(count) filter (where decision = 'declined') as declined,
  round(coalesce(sum(count) filter (where decision = 'accepted'), 0)::numeric
    / nullif(sum(count) filter (where decision in ('accepted', 'declined')), 0), 4) as opt_in_rate,
  sum(count) filter (where decision = 'withdrawn') as withdrawn
from consent_daily
group by 1, 2, 3;

create view v_consent_by_source as
select
  app_id,
  date_trunc('week', day)::date as week,
  platform,
  source,
  coalesce(sum(count) filter (where decision = 'accepted'), 0) as accepted,
  coalesce(sum(count) filter (where decision = 'declined'), 0) as declined,
  coalesce(sum(count) filter (where decision = 'withdrawn'), 0) as withdrawn,
  round(coalesce(sum(count) filter (where decision = 'accepted'), 0)::numeric
    / nullif(sum(count) filter (where decision in ('accepted', 'declined')), 0), 4) as opt_in_rate,
  coalesce(sum(count) filter (where decision = 'accepted'), 0)
    - coalesce(sum(count) filter (where decision = 'withdrawn'), 0) as net_opt_ins
from consent_daily
group by 1, 2, 3, 4;
