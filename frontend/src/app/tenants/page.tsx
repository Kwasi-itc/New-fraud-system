import { ArrowRight, Building2, ContactRound } from "lucide-react";
import { currentWorkspace, listTenants, type Tenant } from "@/lib/server/workspace";

export const dynamic = "force-dynamic";

export default async function TenantDirectory({ searchParams }: {
  searchParams: Promise<{ error?: string }>;
}) {
  const [workspace, query] = await Promise.all([currentWorkspace(), searchParams]);
  let tenants: Tenant[] = [];
  let unavailable = false;
  try {
    tenants = await listTenants();
  } catch (error) {
    console.error("Tenant directory unavailable", error);
    unavailable = true;
  }
  const field = "mt-1 block w-full rounded-lg border border-slate-300 bg-white px-3 py-2 font-normal outline-blue-600";
  return (
    <main className="min-h-screen bg-[#f5f8fc] px-5 py-14 text-slate-900 md:py-24">
      <form action="/api/workspace" method="post" className="mx-auto max-w-4xl">
        <p className="text-xs font-bold tracking-[0.16em] text-[#1f4f96]">FRAUD CONTROL CENTER</p>
        <h1 className="mt-3 text-3xl font-semibold tracking-tight">Choose a tenant</h1>
        <p className="mt-2 text-sm text-slate-600">Open workspace. Anyone with access can view and change data in every tenant.</p>
        {query.error && <p role="alert" className="mt-5 text-sm text-red-800">
          {query.error === "profile" ? "Enter a name and email, with an optional HTTPS picture URL, or clear all three fields." : "Could not open that tenant. Refresh the list and try again."}
        </p>}
        <div className="mt-8 grid items-start gap-6 md:grid-cols-[1fr_310px]">
          <section aria-label="All tenants" className="grid gap-3">
            {unavailable ? <p role="alert">The tenant directory is unavailable. <a href="/tenants" className="underline">Try again</a></p> :
              tenants.length === 0 ? <p>No tenants yet. Create a tenant through the Data Model API to get started.</p> :
              tenants.map(tenant => (
                <button name="tenant" value={tenant.id} type="submit" key={tenant.id}
                  className="group flex w-full items-center gap-4 rounded-xl border border-slate-200 bg-white p-5 text-left shadow-sm transition hover:border-blue-400 hover:shadow-md focus-visible:outline-blue-600">
                  <span className="rounded-lg bg-blue-50 p-3 text-blue-800"><Building2 size={21} /></span>
                  <span className="min-w-0 flex-1">
                    <span className="block break-words font-semibold">{tenant.name}</span>
                    <span className="mt-1 block break-all font-mono text-xs text-slate-500">{tenant.id}</span>
                    <span className="mt-2 block text-xs capitalize text-slate-600">{tenant.status}{workspace?.session.tenant_id === tenant.id ? " · Selected" : ""}</span>
                  </span>
                  <ArrowRight className="text-blue-800 transition-transform group-hover:translate-x-1" size={19} />
                </button>
              ))}
          </section>
          <aside className="rounded-xl border border-slate-200 bg-white p-5 shadow-sm">
            <h2 className="flex items-center gap-2 font-semibold"><ContactRound size={18} />Optional case profile</h2>
            <p className="mt-2 text-sm leading-relaxed text-slate-600">Case contributors can see these details. They are self-reported. Leave all fields blank to work anonymously.</p>
            <fieldset className="mt-4 grid gap-3 text-sm font-medium">
              <label>Name<input name="name" maxLength={100} autoComplete="off" className={field} /></label>
              <label>Email<input name="email" type="email" maxLength={254} autoComplete="off" className={field} /></label>
              <label>Profile picture URL<input name="picture" type="url" placeholder="https://" maxLength={2048} autoComplete="off" className={field} /></label>
            </fieldset>
            <p className="mt-4 text-xs text-slate-500">Choose a tenant to apply these details. Selecting another tenant clears the previous profile.</p>
          </aside>
        </div>
      </form>
    </main>
  );
}
