import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
export default async function LoginPage({ searchParams }: { searchParams: Promise<{ error?: string; signed_out?: string }> }) {
  const { error, signed_out: signedOut } = await searchParams;
  return <Card className="w-full rounded-3xl bg-white"><CardHeader><CardTitle>Sign in</CardTitle><CardDescription>Use your organization account to access ITC Fraud System.</CardDescription></CardHeader>
    <CardContent className="space-y-4">{signedOut === "1" && <p role="status" className="text-sm text-emerald-700">You have signed out.</p>}
      {signedOut === "incomplete" && <p role="alert" className="text-sm text-amber-800">You are signed out of this application, but sign-out at your organization’s identity provider could not be confirmed. Close all browser windows before someone else uses this device.</p>}
      {error && <p role="alert" className="text-sm text-red-700">Sign-in could not complete. Your account may need platform access from an administrator. Please try again or contact your administrator.</p>}
      <form action="/api/auth/start" method="post"><Button type="submit" className="w-full">Continue to sign in</Button></form>
    </CardContent></Card>;
}
