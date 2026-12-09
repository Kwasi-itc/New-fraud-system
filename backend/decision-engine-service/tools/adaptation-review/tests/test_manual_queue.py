import threading
import time
import unittest
from adaptation_review.manual_queue import DispatchCapacity


class ManualCapacityTests(unittest.TestCase):
    def test_scheduled_and_manual_waiters_share_fifo_capacity(self):
        capacity=DispatchCapacity(1)
        stop=threading.Event()
        order=[]
        def job(name):
            with capacity.slot(stop) as acquired:
                self.assertTrue(acquired)
                order.append(name)
        with capacity.slot(stop) as acquired:
            self.assertTrue(acquired)
            first=threading.Thread(target=job,args=('manual',));first.start()
            deadline=time.monotonic()+3
            while len(capacity.waiters)<1 and time.monotonic()<deadline:time.sleep(.01)
            second=threading.Thread(target=job,args=('scheduled',));second.start()
            while len(capacity.waiters)<2 and time.monotonic()<deadline:time.sleep(.01)
            self.assertEqual(capacity.active,1)
            self.assertEqual(len(capacity.waiters),2)
        first.join(timeout=3);second.join(timeout=3)
        self.assertFalse(first.is_alive());self.assertFalse(second.is_alive())
        self.assertEqual(order,['manual','scheduled'])
        self.assertEqual(capacity.active,0)

    def test_shutdown_cancels_queued_work_without_leaking_capacity(self):
        capacity=DispatchCapacity(1)
        stop=threading.Event()
        cancelled=[]
        def waiting():
            with capacity.slot(stop) as acquired:cancelled.append(not acquired)
        with capacity.slot(threading.Event()):
            thread=threading.Thread(target=waiting);thread.start()
            deadline=time.monotonic()+3
            while not capacity.waiters and time.monotonic()<deadline:time.sleep(.01)
            stop.set();thread.join(timeout=3)
            self.assertEqual(cancelled,[True])
        self.assertEqual(capacity.active,0)
        self.assertFalse(capacity.waiters)
