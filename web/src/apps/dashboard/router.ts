import type { RouteRecordRaw } from "vue-router";
import { synckoshURL, termulaaURL } from "./elsewhere";

function movedTo(path: string, url: string): RouteRecordRaw {
  return {
    path,
    component: {},
    beforeEnter: () => {
      window.location.replace(url);
      return false;
    },
  };
}

export const routes: RouteRecordRaw[] = [
  { path: "/", name: "home", component: () => import("./pages/Home.vue") },
  { path: "/start", name: "start", component: () => import("./pages/Start.vue") },
  { path: "/info", name: "info", component: () => import("./pages/Info.vue") },
  { path: "/teams", name: "teams", component: () => import("./pages/Teams.vue") },
  { path: "/teams/:teamId", name: "team", component: () => import("./pages/TeamDetail.vue") },
  { path: "/directories", name: "directories", component: () => import("./pages/Directories.vue") },
  { path: "/directories/:dirId", name: "directory", component: () => import("./pages/DirDetail.vue") },
  { path: "/directories/:dirId/graph", name: "directory-graph", component: () => import("./pages/DirGraph.vue") },
  { path: "/tasks", name: "tasks", component: () => import("./pages/Tasks.vue") },
  { path: "/connectors", name: "connectors", component: () => import("./pages/Connectors.vue") },
  { path: "/activity", name: "activity", component: () => import("./pages/Activity.vue") },
  movedTo("/termulaa", termulaaURL),
  movedTo("/notifications", termulaaURL),
  movedTo("/sync-buckets", synckoshURL),
  { path: "/invite/:token", name: "invite", component: () => import("./pages/InviteAccept.vue") },
  { path: "/:pathMatch(.*)*", redirect: "/" },
];
