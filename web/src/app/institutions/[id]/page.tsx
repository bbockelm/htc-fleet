import { InstitutionPage } from './InstitutionPage';

// One page is exported, for the placeholder; the server gives it for every id.
export function generateStaticParams() {
  return [{ id: '_' }];
}

export default function Page() {
  return <InstitutionPage />;
}
