import { NextResponse } from "next/server";
import { withAuth } from "@/lib/with-auth";

const BACKEND_API = `${process.env.BACKEND_API_URL}/api/v1`;

// Get the job roles that crawled ads mention but the occupation classification doesn't have yet.
// Reading them needs `occupation-suggestions:read`, so the token is sent.
export const GET = withAuth(async (_request, { token }) => {
  const backendUrl = `${BACKEND_API}/occupation/suggestions`;

  try {
    const response = await fetch(backendUrl, {
      headers: { Authorization: `Bearer ${token}` },
    });

    if (!response.ok) {
      const errorBody = await response.json().catch(() => null);
      console.error("[occupation-suggestions] backend error body:", errorBody);
      return NextResponse.json(
        { error: "Backend returned an error", details: errorBody },
        { status: response.status }
      );
    }

    const data = await response.json();
    return NextResponse.json(data);
  } catch (error) {
    console.error("[occupation-suggestions] fetch failed:", error);
    return NextResponse.json(
      { error: "Failed to fetch occupation suggestions" },
      { status: 500 }
    );
  }
});
