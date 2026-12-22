import { A, PageHead } from "../components";

export default () => (
  <>
    <PageHead title="Page not found">There is no page at this address.</PageHead>
    <p className="wrap actions last"><A className="btn" to="/">Go to the home page</A><A className="btn ghost" to="/docs/">Read the docs</A></p>
  </>
);
