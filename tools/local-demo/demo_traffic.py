"""Synthetic population and traffic of the demo: backdated history, live traffic and named attacks.

Everything here is synthetic: merchants `merchant-a`..., clients `client-a`..., wallets with the
reserved-looking prefix 2330000 / 2335900, IP addresses only from the documentation ranges
(198.51.100.0/24 and 203.0.113.0/24 for normal callers, 192.0.2.0/24 for attackers).
"""

from __future__ import annotations

import math
import random
import uuid
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from typing import Any, Iterator

UTC = timezone.utc

# Relative activity by hour of day (UTC, which is local time for GHS traffic).
WALLET_HOURLY = [0.15, 0.08, 0.05, 0.05, 0.08, 0.2, 0.45, 0.8, 1.1, 1.3, 1.35, 1.3, 1.25, 1.2, 1.15, 1.1, 1.1,
                 1.2, 1.3, 1.25, 1.0, 0.75, 0.5, 0.3]
# Disbursement batches are uploaded during office hours only.
DISB_HOURLY = [0, 0, 0, 0, 0, 0, 0, 0.2, 0.8, 1.3, 1.4, 1.2, 0.9, 1.0, 1.2, 1.1, 0.8, 0.3, 0, 0, 0, 0, 0, 0]

# One rate model drives both the backdated history and live traffic, so live traffic continues the
# baselines instead of dwarfing them (a live rate far above the history would make every volume
# rule and count feature fire on normal traffic).
WALLET_RATE_PER_HOUR = 3600.0      # wallet transactions per hour at hourly weight 1.0 (about 1/s)
DISB_BATCHES_PER_CLIENT_HOUR = 1.5  # batch uploads per client per hour at hourly weight 1.0
WEEKEND_WALLET, WEEKEND_DISB = 0.7, 0.3


def wallet_rate(ts: datetime, scale: float = 1.0) -> float:
    """Expected wallet transactions per second at `ts`."""
    weekend = WEEKEND_WALLET if ts.weekday() >= 5 else 1.0
    return WALLET_RATE_PER_HOUR * WALLET_HOURLY[ts.hour] * weekend * scale / 3600.0


def disb_batch_rate(ts: datetime, clients: int, scale: float = 1.0) -> float:
    """Expected batch uploads per second (all clients) at `ts`."""
    weekend = WEEKEND_DISB if ts.weekday() >= 5 else 1.0
    return clients * DISB_BATCHES_PER_CLIENT_HOUR * DISB_HOURLY[ts.hour] * weekend * scale / 3600.0


CATEGORIES = ["retail", "food", "transport", "utilities", "gaming", "services"]
NETWORKS = ["network_a", "network_b", "network_c"]
NORMAL_AGENTS = ["MerchantPOS/3.2", "okhttp/4.12.0", "Java/17 merchant-sdk/2.1", "Dart/3.3 (dart:io)", "PHP-SDK/5.4",
                 "MerchantWeb/1.9", "node-fetch/3.3", ".NET merchant-client/6.0"]
COLLECTION_NARRATIONS = ["Order payment", "Bill payment", "Ticket", "Subscription", "Top-up", "Invoice settlement", "Delivery fee"]
PAYOUT_NARRATIONS = ["Refund", "Winnings payout", "Cashback", "Agent commission", "Supplier settlement", "Salary advance"]


def iso(ts: datetime) -> str:
    return ts.astimezone(UTC).strftime("%Y-%m-%dT%H:%M:%S.%f")[:-3] + "Z"


@dataclass
class Merchant:
    merchant_id: str
    name: str
    category: str
    weight: float           # share of the tenant's traffic
    collection_median: float
    payout_median: float
    payout_share: float
    keys: list["ApiKey"] = field(default_factory=list)
    dormant: bool = False


@dataclass
class ApiKey:
    key_id: str
    merchant_id: str
    home_ip: str
    user_agent: str


@dataclass
class Client:
    client_id: str
    name: str
    sector: str
    float_account_id: str
    batch_median: int
    amount_median: float
    channel: str
    makers: list[str]
    checkers: list[str]
    beneficiaries: list[tuple[str, str]]


def wallet_population() -> list[Merchant]:
    rng = random.Random(1001)
    merchants: list[Merchant] = []
    for i, letter in enumerate("abcdefghijkl"):
        category = CATEGORIES[i % len(CATEGORIES)]
        merchant = Merchant(
            merchant_id=f"merchant-{letter}", name=f"Merchant {letter.upper()} (synthetic)", category=category,
            weight=round(rng.uniform(0.5, 1.6), 2), collection_median=round(rng.uniform(25, 160), 2),
            payout_median=round(rng.uniform(150, 900), 2), payout_share=0.35 if category == "gaming" else rng.uniform(0.08, 0.22),
            dormant=letter == "k")
        for n in range(1, (3 if i % 4 == 0 else 2)):
            octet = 10 + i * 4 + n
            ip = f"198.51.100.{octet}" if i % 2 == 0 else f"203.0.113.{octet}"
            merchant.keys.append(ApiKey(f"key-merchant-{letter}-{n}", merchant.merchant_id, ip, NORMAL_AGENTS[(i + n) % len(NORMAL_AGENTS)]))
        merchants.append(merchant)
    return merchants


FLOATS = {"float-1": ["a", "b", "c"], "float-2": ["d", "e"], "float-3": ["f", "g", "h"]}
FLOAT_CAPACITY = 2_500_000.0  # topped up every morning at 07:00; covers a normal day of payouts


def disbursement_population() -> list[Client]:
    rng = random.Random(2002)
    sectors = ["agriculture", "logistics", "education", "health", "retail", "ngo"]
    clients: list[Client] = []
    for i, letter in enumerate("abcdefgh"):
        float_id = next(f for f, members in FLOATS.items() if letter in members)
        bens = [(f"23359{i}{n:05d}", f"Beneficiary {letter.upper()}-{n:04d}") for n in range(1, 401)]
        clients.append(Client(
            client_id=f"client-{letter}", name=f"Client {letter.upper()} (synthetic)", sector=sectors[i % len(sectors)],
            float_account_id=float_id, batch_median=rng.choice([12, 18, 25, 30, 40]), amount_median=round(rng.uniform(120, 650), 2),
            channel=["portal", "api", "sftp"][i % 3], makers=[f"ops-{letter}-1", f"ops-{letter}-2"],
            checkers=[f"approver-{letter}-1", f"approver-{letter}-2"], beneficiaries=bens))
    return clients


def entity_rows(slug: str, start: datetime) -> dict[str, list[dict[str, Any]]]:
    if slug == "wallet-api":
        merchants = wallet_population()
        return {
            "merchants": [{"object_id": m.merchant_id, "merchant_name": m.name, "category": m.category, "status": "active",
                           "onboarded_at": iso(start - timedelta(days=200))} for m in merchants],
            "api_keys": [{"object_id": k.key_id, "merchant_id": m.merchant_id, "label": f"{m.merchant_id} live key {k.key_id[-1]}",
                          "environment": "live", "created_at": iso(start - timedelta(days=120))} for m in merchants for k in m.keys],
        }
    clients = disbursement_population()
    return {
        "clients": [{"object_id": c.client_id, "client_name": c.name, "sector": c.sector, "status": "active"} for c in clients],
        "float_accounts": [{"object_id": f, "label": f"Shared float {f[-1]}", "currency": "GHS"} for f in FLOATS],
    }


def _lognormal(rng: random.Random, median: float, sigma: float = 0.55) -> float:
    return median * math.exp(rng.gauss(0, sigma))


class WalletGenerator:
    """Normal merchant traffic. `rate_per_hour` is the tenant-wide mean at hourly weight 1.0."""

    def __init__(self, seed: int, scale: float = 1.0) -> None:
        self.rng = random.Random(seed)
        self.merchants = wallet_population()
        self.scale = scale
        self.wallets = [f"2330000{n:05d}" for n in range(1, 4001)]

    def active_merchants(self, ts: datetime, history_start: datetime | None) -> list[Merchant]:
        out = []
        for m in self.merchants:
            if m.dormant:
                # The dormant merchant traded only in the first week of the history window.
                if history_start is None or ts > history_start + timedelta(days=6):
                    continue
            out.append(m)
        return out

    def transaction(self, ts: datetime, history_start: datetime | None = None) -> dict[str, Any] | None:
        merchants = self.active_merchants(ts, history_start)
        if not merchants:
            return None
        merchant = self.rng.choices(merchants, weights=[m.weight * (3 if m.dormant else 1) for m in merchants])[0]
        key = self.rng.choice(merchant.keys)
        payout = self.rng.random() < merchant.payout_share
        amount = _lognormal(self.rng, merchant.payout_median if payout else merchant.collection_median)
        amount = round(min(amount, 15000.0), 2)
        return {
            "object_id": f"wtx-{uuid.uuid4().hex[:20]}", "merchant_id": merchant.merchant_id, "merchant_category": merchant.category,
            "key_id": key.key_id, "txn_type": "payout" if payout else "collection", "amount": max(amount, 2.0), "currency": "GHS",
            "customer_wallet": self.rng.choice(self.wallets), "network": self.rng.choices(NETWORKS, weights=[5, 3, 2])[0],
            "source_ip": key.home_ip, "user_agent": key.user_agent,
            "route": "/v1/payouts" if payout else "/v1/collections",
            "narration": self.rng.choice(PAYOUT_NARRATIONS if payout else COLLECTION_NARRATIONS),
            "status": self.rng.choices(["success", "failed", "pending"], weights=[93, 5, 2])[0], "created_at": iso(ts),
        }

    def history(self, start: datetime, end: datetime) -> Iterator[dict[str, Any]]:
        """Poisson arrivals with the diurnal curve and quieter weekends."""
        hour = start.replace(minute=0, second=0, microsecond=0)
        while hour < end:
            expected = wallet_rate(hour, self.scale) * 3600.0
            for _ in range(_poisson(self.rng, expected)):
                ts = hour + timedelta(seconds=self.rng.uniform(0, 3600))
                if start <= ts < end:
                    row = self.transaction(ts, history_start=start)
                    if row:
                        yield row
            hour += timedelta(hours=1)


class DisbursementGenerator:
    """Batches of payout lines; float balances drop with each payout and are topped up every morning."""

    def __init__(self, seed: int) -> None:
        self.rng = random.Random(seed)
        self.clients = disbursement_population()
        self.balances = {f: FLOAT_CAPACITY * self.rng.uniform(0.7, 1.0) for f in FLOATS}
        self.last_topup: dict[str, datetime] = {}

    def _topup(self, float_id: str, ts: datetime) -> None:
        day = ts.replace(hour=7, minute=0, second=0, microsecond=0)
        if ts >= day and self.last_topup.get(float_id) != day:
            self.last_topup[float_id] = day
            self.balances[float_id] = FLOAT_CAPACITY

    def line(self, client: Client, batch_id: str, batch_size: int, ts: datetime, *, amount: float | None = None,
             beneficiary: tuple[str, str] | None = None, initiated_by: str | None = None, approved_by: str | None = None,
             channel: str | None = None) -> dict[str, Any]:
        self._topup(client.float_account_id, ts)
        value = round(amount if amount is not None else min(_lognormal(self.rng, client.amount_median, 0.5), 8000.0), 2)
        before = round(self.balances[client.float_account_id], 2)
        self.balances[client.float_account_id] = max(before - value, 0.0)
        ben = beneficiary or self.rng.choice(client.beneficiaries)
        return {
            "object_id": f"dpo-{uuid.uuid4().hex[:20]}", "client_id": client.client_id, "batch_id": batch_id, "batch_size": batch_size,
            "amount": max(value, 5.0), "currency": "GHS", "beneficiary_account": ben[0], "beneficiary_name": ben[1],
            "float_account_id": client.float_account_id, "float_balance_before": before,
            "initiated_by": initiated_by or self.rng.choice(client.makers), "approved_by": approved_by or self.rng.choice(client.checkers),
            "channel": channel or client.channel, "status": self.rng.choices(["success", "failed", "pending"], weights=[95, 3, 2])[0],
            "created_at": iso(ts),
        }

    def batch(self, client: Client, ts: datetime, spread_seconds: float = 120.0) -> list[dict[str, Any]]:
        size = max(3, int(round(_lognormal(self.rng, client.batch_median, 0.3))))
        batch_id = f"batch-{client.client_id[-1]}-{uuid.uuid4().hex[:8]}"
        maker, checker = self.rng.choice(client.makers), self.rng.choice(client.checkers)
        rows = []
        for i in range(size):
            rows.append(self.line(client, batch_id, size, ts + timedelta(seconds=spread_seconds * i / size),
                                  initiated_by=maker, approved_by=checker))
        return rows

    def history(self, start: datetime, end: datetime, scale: float = 1.0) -> Iterator[dict[str, Any]]:
        """Batch uploads at office hours (fewer at weekends), with the same rate model as live traffic."""
        hour = start.replace(minute=0, second=0, microsecond=0)
        while hour < end:
            uploads = sorted(hour + timedelta(seconds=self.rng.uniform(0, 3300))
                             for _ in range(_poisson(self.rng, disb_batch_rate(hour, len(self.clients), scale) * 3600.0)))
            for ts in uploads:
                if start <= ts < end:
                    yield from self.batch(self.rng.choice(self.clients), ts)
            hour += timedelta(hours=1)


def _poisson(rng: random.Random, lam: float) -> int:
    if lam <= 0:
        return 0
    if lam > 30:
        return max(0, int(round(rng.gauss(lam, math.sqrt(lam)))))
    threshold, k, p = math.exp(-lam), 0, 1.0
    while True:
        p *= rng.random()
        if p <= threshold:
            return k
        k += 1


# --- Attacks -----------------------------------------------------------------------------------

@dataclass
class AttackStep:
    tenant: str            # "wallet-api" | "disbursements"
    record: dict[str, Any]
    pause: float           # seconds to wait before sending
    note: str


def attacker_ip(rng: random.Random) -> str:
    return f"192.0.2.{rng.randint(10, 250)}"


def scripting_agent(rng: random.Random, family: str) -> str:
    """A fresh version string each run so the per-key novelty sets see a never-seen value."""
    templates = {"python": "python-requests/2.{a}.{b}", "curl": "curl/8.{a}.{b}", "go": "Go-http-client/1.{b} build{a}",
                 "wget": "Wget/1.{a}.{b}"}
    return templates[family].format(a=rng.randint(10, 99), b=rng.randint(0, 9))


def attack_steps(name: str, wallet: WalletGenerator, disb: DisbursementGenerator, now: datetime) -> list[AttackStep]:
    rng = random.Random()
    merchants = {m.merchant_id: m for m in wallet.merchants}
    clients = {c.client_id: c for c in disb.clients}
    steps: list[AttackStep] = []

    def wtx(merchant: Merchant, key: ApiKey, ts: datetime, **overrides: Any) -> dict[str, Any]:
        row = wallet.transaction(ts)
        assert row is not None
        row.update(merchant_id=merchant.merchant_id, merchant_category=merchant.category, key_id=key.key_id,
                   source_ip=key.home_ip, user_agent=key.user_agent, status="success")
        row.update(overrides)
        return row

    if name == "stolen-key":
        merchant = merchants[rng.choice(["merchant-c", "merchant-e", "merchant-g"])]
        key, ip, agent = merchant.keys[0], attacker_ip(rng), scripting_agent(rng, "python")
        for i in range(8):
            amount = round(rng.uniform(3500, 9500), 2)
            steps.append(AttackStep("wallet-api", wtx(merchant, key, now, txn_type="payout", route="/v1/payouts", amount=amount,
                                                      source_ip=ip, user_agent=agent, narration="Payout",
                                                      customer_wallet=f"23300009{rng.randint(1000, 9999)}"),
                                    0.0 if i == 0 else 1.5, f"stolen key {key.key_id} from {ip}: payout {amount:,.2f}"))
    elif name == "multi-key-source":
        ip, agent = attacker_ip(rng), scripting_agent(rng, "go")
        victims = rng.sample([m for m in wallet.merchants if not m.dormant], 6)
        for i, merchant in enumerate(victims):
            key = merchant.keys[0]
            amount = round(rng.uniform(800, 2500), 2)
            steps.append(AttackStep("wallet-api", wtx(merchant, key, now, txn_type="payout", route="/v1/payouts", amount=amount,
                                                      source_ip=ip, user_agent=agent, narration="Settlement"),
                                    0.0 if i == 0 else 1.5, f"{ip} presents {key.key_id} ({i + 1} distinct keys)"))
    elif name == "probe-then-payout":
        merchant = merchants[rng.choice(["merchant-b", "merchant-d", "merchant-h"])]
        key, ip, agent = merchant.keys[0], attacker_ip(rng), scripting_agent(rng, "curl")
        for i in range(5):
            steps.append(AttackStep("wallet-api", wtx(merchant, key, now, txn_type="collection", route="/v1/collections", amount=1.0,
                                                      source_ip=ip, user_agent=agent, narration=rng.choice(["test", "ping", "check 1"]),
                                                      customer_wallet=f"23300008{rng.randint(1000, 9999)}"),
                                    0.0 if i == 0 else 1.0, f"probe debit GHS 1.00 on {key.key_id} from {ip}"))
        steps.append(AttackStep("wallet-api", wtx(merchant, key, now, txn_type="payout", route="/v1/payouts", amount=18500.0,
                                                  source_ip=ip, user_agent=agent, narration="Payout"),
                                2.0, f"cash-out payout GHS 18,500.00 on {key.key_id}"))
    elif name == "dormant-merchant":
        merchant = merchants["merchant-k"]
        key = merchant.keys[0]
        for i in range(4):
            amount = round(rng.uniform(7000, 12000), 2)
            steps.append(AttackStep("wallet-api", wtx(merchant, key, now, txn_type="payout", route="/v1/payouts", amount=amount,
                                                      narration="Supplier settlement"),
                                    0.0 if i == 0 else 2.0, f"dormant {merchant.merchant_id} payout {amount:,.2f}"))
    elif name == "float-drain":
        client = clients["client-c"]
        batch_id = f"batch-c-{uuid.uuid4().hex[:8]}"
        # Late in the day the shared float is already low: record today's top-up as done, then set the balance.
        disb._topup(client.float_account_id, now)
        disb.balances[client.float_account_id] = round(rng.uniform(380_000, 450_000), 2)
        maker, checker = client.makers[0], client.checkers[0]
        for i in range(24):
            amount = round(rng.uniform(12000, 18000), 2)
            row = disb.line(client, batch_id, 24, now, amount=amount, initiated_by=maker, approved_by=checker)
            steps.append(AttackStep("disbursements", row, 0.0 if i == 0 else 0.8,
                                    f"{client.client_id} drains {client.float_account_id}: {amount:,.2f} of {row['float_balance_before']:,.2f}"))
    elif name == "oversized-batch":
        client = clients["client-f"]
        batch_id = f"batch-f-{uuid.uuid4().hex[:8]}"
        maker = client.makers[0]
        for i in range(20):
            ben = (f"2335990{rng.randint(10000, 99999)}", f"New Beneficiary {rng.randint(1000, 9999)}")
            row = disb.line(client, batch_id, 900, now, amount=round(rng.uniform(400, 1500), 2), beneficiary=ben,
                            initiated_by=maker, approved_by=maker, channel="api")
            steps.append(AttackStep("disbursements", row, 0.0 if i == 0 else 0.6,
                                    f"line {i + 1}/20 of a self-approved 900-line batch to a new beneficiary"))
    else:
        raise ValueError(f"unknown attack {name!r}")
    return steps


ATTACKS = ["stolen-key", "multi-key-source", "probe-then-payout", "dormant-merchant", "float-drain", "oversized-batch"]
