import { NextResponse } from "next/server";
import { withAuth } from "@/lib/with-auth";

const BACKEND_API = `${process.env.BACKEND_API_URL}/api/v1`;

// Reject a suggestion (needs `occupation-suggestions:delete`). Adding one as an occupation group
// is the ordinary POST /occupation/occupation-groups with its `suggestion_id`.
export const DELETE = withAuth<{ params: Promise<{ id: string }> }>(async (_request, { params, token }) => {
  const { id } = await params;
  const backendUrl = `${BACKEND_API}/occupation/suggestions/${encodeURIComponent(id)}`;

  try {
    const response = await fetch(backendUrl, {
      method: "DELETE",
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
    console.error("[occupation-suggestions] reject failed:", error);
    return NextResponse.json(
      { error: "Failed to reject occupation suggestion" },
      { status: 500 }
    );
  }
});
