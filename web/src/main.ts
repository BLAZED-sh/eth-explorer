import { createApp } from "vue";
import App from "./App.vue";
import { router } from "./routes";
import { initLiveStream, setLivePage } from "./ws";
import { loadHead } from "./store";
import "./style.css";

initLiveStream();
router.afterEach((to) => {
  const live = to.meta.live === true;
  setLivePage(live);
  // The nav bar's latest-block link comes from the stream on live pages.
  if (!live) loadHead();
});
createApp(App).use(router).mount("#app");
