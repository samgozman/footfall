-- A flow is one flow_id. iOS ends a session on every background, so grouping by session too split
-- any flow that outlived an app switch into an `open` fragment and a finished one.
-- session_id stays, as the session the flow started in, so the view keeps its columns.
create or replace view v_flows as
select
  app_id,
  install_id,
  (array_agg(session_id order by ts, seq))[1] as session_id,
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
group by app_id, install_id, flow_id;
