import { A, PageHead } from "../components";

export default () => (
  <>
    <PageHead title={<>This step <em>never started</em></>}>There is no page here. The journal has nothing under this address.</PageHead>
    <p className="wrap actions last"><A className="btn" to="/">Go to the home page</A><A className="btn ghost" to="/docs/">Read the docs</A></p>
  </>
);
