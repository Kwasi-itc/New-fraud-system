import { NextResponse } from "next/server";
import { listTenants, profileCookie, workspaceCookie, privateHeaders } from "@/lib/server/workspace";

// Only fetch the directory when the sidebar picker opens.
export async function GET() {
  try {
    const tenants = await listTenants();
    return NextResponse.json({ tenants }, { headers: privateHeaders });
  } catch (error) {
    console.error("Tenant directory unavailable", error);
    return NextResponse.json({ error: "Tenant directory unavailable" }, { status: 503, headers: privateHeaders });
  }
}

export async function POST(request: Request) {
  const origin = new URL(process.env.APP_ORIGIN ?? request.url).origin;
  if (request.headers.get("origin") !== origin) {
    return new Response("Invalid request origin.", { status: 403 });
  }
  const redirect = (path: string) => new NextResponse(null, {
    status: 303, headers: { ...privateHeaders, Location: path },
  });
  if (!request.headers.get("content-type")?.startsWith("application/x-www-form-urlencoded") ||
      Number(request.headers.get("content-length") ?? "0") > 16384) {
    return new Response("Invalid workspace selection.", { status: 400 });
  }
  const reader = request.body?.getReader();
  if (!reader) return new Response("Missing selection.", { status: 400 });
  const chunks: Uint8Array[] = [];
  let size = 0;
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    size += value.length;
    if (size > 16384) {
      await reader.cancel();
      return new Response("Selection too large.", { status: 413 });
    }
    chunks.push(value);
  }
  const form = new URLSearchParams(Buffer.concat(chunks).toString("utf8"));
  const name = String(form.get("name") ?? "").trim();
  const email = String(form.get("email") ?? "").trim();
  const picture = String(form.get("picture") ?? "").trim();
  let profile = "";
  if (name || email || picture) {
    if (!name || name.length > 100 || email.length > 254 || !/^[^\s@]+@[^\s@]+$/.test(email) || picture.length > 2048) {
      return redirect("/tenants?error=profile");
    }
    if (picture) {
      const url = URL.canParse(picture) ? new URL(picture) : null;
      if (!url || url.protocol !== "https:" || url.username || url.password) return redirect("/tenants?error=profile");
    }
    profile = Buffer.from(JSON.stringify({ name, email, profile_picture_url: picture })).toString("base64url");
    if (profile.length > 3900) return redirect("/tenants?error=profile");
  }
  let tenants;
  try {
    tenants = await listTenants();
  } catch (error) {
    console.error("Could not validate workspace selection", error);
    return redirect("/tenants?error=tenant");
  }
  const tenant = tenants.find(t => t.id === form.get("tenant"));
  if (!tenant) return redirect("/tenants?error=tenant");
  const response = redirect("/dashboard");
  const options = { path: "/", sameSite: "lax", httpOnly: true, secure: origin.startsWith("https:") } as const;
  const selection = Buffer.from(JSON.stringify({ id: tenant.id, name: tenant.name })).toString("base64url");
  response.cookies.set(workspaceCookie, selection, options);
  if (profile) response.cookies.set(profileCookie, `${tenant.id}.${profile}`, options);
  else response.cookies.delete(profileCookie);
  return response;
}
