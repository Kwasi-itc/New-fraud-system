import { PrivateScreeningLists } from "@/components/screening/private-lists";
import { platformSession } from "@/lib/server/auth";
export default async function PrivateListsPage() {
  const session = await platformSession();
  if (!session) return <p className="p-8" role="alert">Sign in to manage private lists.</p>;
  // The screening service enforces this again; this only avoids opening a page whose reads would be refused.
  if (!session.session.capabilities.includes("private-lists:read")) return <p className="p-8" role="alert">Your role doesn&apos;t include private screening lists.</p>;
  return <PrivateScreeningLists key={`${session.session.tenant_id}:${session.session.user_id}`} />;
}
