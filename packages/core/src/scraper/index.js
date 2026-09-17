const { scrapeTodo } = require('./todo');
const { scrapeAssignments } = require('./assignments');
const { scrapeNotifications } = require('./notifications');
const { scrapeInbox } = require('./inbox');
const { scrapeDiscover } = require('./discover');
const { createAuthedPage, BASE_URL } = require('./auth');

module.exports = {
  scrapeTodo,
  scrapeAssignments,
  scrapeNotifications,
  scrapeInbox,
  scrapeDiscover,
  createAuthedPage,
  BASE_URL,
};
