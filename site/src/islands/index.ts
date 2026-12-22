import type { ComponentType } from "react";
import CrashDemo from "./CrashDemo";
import Tabs from "./Tabs";
import Throughput from "./Throughput";

/** The only components that run in the browser; everything else is static HTML. */
export const islands = { CrashDemo, Tabs, Throughput };
export type IslandName = keyof typeof islands;
export const component = (name: string) => islands[name as IslandName] as ComponentType<object>;
