import { computed, ref } from "vue";
import { start as startApi } from "@/shared/api";
import type { StartState } from "@/shared/types";

// How far the user is with Get started, shared by the page, the nav and the
// home route.
const state = ref<StartState | null>(null);

const finished = (s: StartState): boolean => s.connected && !!s.saved;

async function refresh(): Promise<StartState> {
  return (state.value = await startApi.get());
}

async function make(): Promise<StartState> {
  return (state.value = await startApi.make());
}

export function useStart() {
  return {
    state,
    unfinished: computed(() => state.value !== null && !finished(state.value)),
    finished,
    refresh,
    make,
  };
}
