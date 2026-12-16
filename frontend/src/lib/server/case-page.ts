import "server-only";
import { currentWorkspace } from "./workspace";

export async function casePageContext(search: Promise<Record<string, string | string[] | undefined>>) {
  const params = await search;
  const current = await currentWorkspace();
  const tenant = current?.session.tenant_id ?? "";
  const session = current ? `${current.session.id}:${current.session.version}` : "signed-out";
  const capabilities = current?.session.capabilities ?? [];
  return { tenant, session, params, capabilities };
}
