declare const __SITE_URL__: string;

export const SITE_URL = __SITE_URL__;
export const REPO = "https://github.com/ErnandesCavalheiro/sinuelo";
export const blob = (path: string) => `${REPO}/blob/main/${path}`;

/** A site path ("/docs/") with the base it is served under. */
export const url = (path: string) => import.meta.env.BASE_URL + path.replace(/^\//, "");
export const absolute = (path: string) => SITE_URL + path.replace(/^\//, "");
