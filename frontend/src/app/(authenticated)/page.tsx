import { redirect } from "next/navigation";

import { platformSession } from "@/lib/server/auth";
import { landingPath } from "@/lib/workspace-areas";

// The single post-sign-in landing decision: sign-in completion and the logo
// both come here, and the resolved session picks the first area its role can open.
export default async function AuthenticatedIndexPage() {
  const identity = await platformSession();
  if (!identity) redirect("/login");
  redirect(landingPath(identity.session.capabilities ?? []));
}
