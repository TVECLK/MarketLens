import HierarchyRoute from "@/components/kpis/HierarchyRoute";
import OccupationSuggestionsPanel from "@/components/kpis/OccupationSuggestionsPanel";

export default function OccupationPage() {
  return (
    <div className="flex-1 min-w-0">
      <OccupationSuggestionsPanel />
      <HierarchyRoute hierarchyId="occupation" />
    </div>
  );
}
