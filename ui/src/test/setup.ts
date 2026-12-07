import "@testing-library/jest-dom/vitest";
import { configure } from "@testing-library/react";

// A hang guard, not a speed limit: findBy and waitFor end on their event, and
// a loaded machine may take long to get there.
configure({ asyncUtilTimeout: 30_000 });
