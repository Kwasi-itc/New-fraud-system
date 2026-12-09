"use client";

import { useState } from "react";
import { usePathname } from "next/navigation";
import { Search, ChevronDown } from "lucide-react";
import { Empty, ErrorState, Loading, Text, useFilters, useRead } from "./shared";
import { displayText } from "./presentation";

type Option = { id: string; label: string; type: string };
type Options = { options: Option[]; has_more: boolean; after_id?: string; after_type?: string };

export function ReferenceFilter({ kind }: { kind: "scenario" | "entity" }) {
  const { search, apply } = useFilters();
  const pathname = usePathname();
  const [open, setOpen] = useState(false);
  const [term, setTerm] = useState("");
  const [pages, setPages] = useState<{id: string; type: string}[]>([]);
  const [chosen, setChosen] = useState<Option | null>(null);
  const cursor = pages.at(-1);
  const params = new URLSearchParams({kind});
  const run = pathname.match(/\/runs\/([^/]+)/)?.[1];
  if (kind === "entity" && run) params.set("run_id",run);
  if (cursor) {params.set("after_id",cursor.id);params.set("after_type",cursor.type);}
  const query = useRead<Options>("reference-options",params,open);
  const active = search.get(kind === "scenario" ? "scenario_id" : "entity_id");
  const title = kind === "scenario" ? "Scenario" : "Entity";
  const options = (query.data?.options ?? []).filter(item => displayText(item.label).toLowerCase().includes(term.toLowerCase()));
  function choose(option: Option | null) {
    setChosen(option);setOpen(false);
    apply(kind === "scenario" ? {scenario_id:option?.id ?? ""} : {entity_type:option?.type ?? "",entity_id:option?.id ?? ""});
  }
  return <div className="ai-field relative">
    <span>{title}</span>
    <button type="button" className="ai-button mt-1 max-w-[300px]" aria-label={`Filter by ${kind}`} aria-expanded={open}
      onClick={() => setOpen(!open)}>
      <span className="truncate"><Text>{active ? chosen?.id === active ? chosen.label : title+" filter applied" : "All "+title.toLowerCase()+"s"}</Text></span><ChevronDown className="size-4" />
    </button>
    {open ? <div role="dialog" aria-label={title+" options"} className="absolute left-0 top-full z-40 mt-2 w-[360px] max-w-[calc(100vw-40px)] rounded-xl border border-slate-200 bg-white p-3 shadow-xl"
      onKeyDown={event => {if(event.key==="Escape"){setOpen(false);event.currentTarget.parentElement?.querySelector("button")?.focus();}}}>
      <label className="flex items-center gap-2 rounded-lg border border-slate-200 p-2"><Search className="size-4" />
        <input aria-label={`Search ${kind} options on this page`} placeholder="Search this page…" value={term} onChange={e=>setTerm(e.target.value)} className="min-w-0 flex-1 text-sm outline-none" />
      </label>
      <button type="button" className="ai-button mt-2" onClick={()=>choose(null)}>Clear filter</button>
      {query.isPending ? <Loading /> : query.error ? <ErrorState error={query.error} retry={()=>void query.refetch()} /> :
        <div className="my-2 max-h-64 overflow-y-auto">{options.length ? options.map(option=>
          <button type="button" key={option.type+":"+option.id} onClick={()=>choose(option)}
            className="block w-full rounded-lg p-3 text-left text-sm hover:bg-slate-50"><Text>{option.label}</Text></button>
        ) : <Empty>No matching options on this page.</Empty>}</div>}
      <div className="flex justify-between gap-2">
        <button type="button" className="ai-button" disabled={!pages.length} onClick={()=>{setPages(pages.slice(0,-1));setTerm("");}}>Previous options</button>
        <button type="button" className="ai-button" disabled={!query.data?.has_more} onClick={()=>{if(query.data?.after_id){setPages([...pages,{id:query.data.after_id,type:query.data.after_type ?? ""}]);setTerm("");}}}>Next options</button>
      </div>
      <button type="button" className="ai-button mt-2" onClick={()=>setOpen(false)}>Close options</button>
    </div> : null}
  </div>;
}
