<template><div></div></template>

<script setup lang="ts">
// The way in: Get started until that is finished, then the directories.
import { onBeforeUnmount, onMounted } from "vue";
import { useRouter } from "vue-router";
import { useSession } from "@/shared/session";
import { useStart } from "../start";

const router = useRouter();
const { isSuperAdmin } = useSession();
const { refresh, finished } = useStart();

// An invite link takes the user elsewhere while this is still asking.
let here = true;
onBeforeUnmount(() => {
  here = false;
});

onMounted(async () => {
  let to = "/directories";
  try {
    if (!isSuperAdmin.value && !finished(await refresh())) to = "/start";
  } catch {
    // The directories page shows what is wrong.
  }
  if (here) void router.replace(to);
});
</script>
