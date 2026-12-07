"""Decision-owned manual request dispatch; reservations are short transactions."""
import threading
from collections import deque
from contextlib import contextmanager


def listen_for_requests(dsn, timeout):
    """Dedicated autocommit listener; notifications carry no tenant data."""
    import psycopg
    conn = psycopg.connect(dsn, autocommit=True, connect_timeout=5,
                           application_name='fraud-adaptation-manual-listener',
                           options=f'-c statement_timeout={timeout*1000}')
    try:
        conn.execute('LISTEN adaptation_review_requests')
    except Exception:
        conn.close()
        raise
    return conn


class DispatchCapacity:
    """FIFO capacity shared by scheduled jobs and the manual dispatcher."""
    def __init__(self, limit):
        self.limit, self.active = limit, 0
        self.waiters = deque()
        self.condition = threading.Condition()

    @contextmanager
    def slot(self, stop):
        ticket, acquired = object(), False
        with self.condition:
            self.waiters.append(ticket)
            while not stop.is_set():
                if self.waiters[0] is ticket and self.active < self.limit:
                    self.waiters.popleft()
                    self.active += 1
                    acquired = True
                    self.condition.notify_all()
                    break
                self.condition.wait(timeout=0.1)
            if not acquired:
                self.waiters.remove(ticket)
                self.condition.notify_all()
        try:
            yield acquired
        finally:
            if acquired:
                with self.condition:
                    self.active -= 1
                    self.condition.notify_all()


def reserve_request(dsn, timeout, ingestion_delay_minutes=5):
    import psycopg
    from psycopg.rows import dict_row
    with psycopg.connect(dsn,autocommit=True,connect_timeout=5,row_factory=dict_row,
                         options=f"-c statement_timeout={timeout*1000} -c lock_timeout=5000") as conn:
        with conn.transaction():
            # Skip active tenant work, including manual work on another replica.
            row=conn.execute("""
                SELECT q.tenant_id::text,q.id::text,q.dispatch_attempts,q.status
                FROM core.adaptation_run_requests q JOIN core.tenants t ON t.id=q.tenant_id
                LEFT JOIN core.adaptation_state s ON s.tenant_id=q.tenant_id
                WHERE q.status IN ('queued','running') AND q.available_at<=clock_timestamp() AND t.status='active'
                  AND (q.window_end IS NULL OR q.window_end<=date_trunc('minute',clock_timestamp()-%s*interval '1 minute','UTC'))
                  AND (s.lease_until IS NULL OR s.lease_until<clock_timestamp())
                ORDER BY q.available_at,q.created_at,q.id FOR UPDATE OF q SKIP LOCKED LIMIT 1
            """,(ingestion_delay_minutes,)).fetchone()
            if row is None: return None
            if row['dispatch_attempts']>=3 and row['status']=='queued':
                conn.execute("UPDATE core.adaptation_run_requests SET status='failed',failure_code='worker_start_failed',finished_at=clock_timestamp() WHERE tenant_id=%s AND id=%s",(row['tenant_id'],row['id']))
                return None
            conn.execute("UPDATE core.adaptation_run_requests SET available_at=clock_timestamp()+interval '60 seconds',dispatch_attempts=dispatch_attempts+1 WHERE tenant_id=%s AND id=%s",(row['tenant_id'],row['id']))
            return {'tenant_id':row['tenant_id'],'request_id':row['id']}
